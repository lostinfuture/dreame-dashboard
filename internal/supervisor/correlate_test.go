package supervisor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dreame-dashboard/internal/ai"
	"dreame-dashboard/internal/config"
	"dreame-dashboard/internal/store"
	"dreame-dashboard/internal/weather"
	"dreame-dashboard/internal/web"
)

func TestComputeCorrelationsPhysicsAndHourly(t *testing.T) {
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	props := map[string]store.PropSnap{
		"2.1":  {Value: float64(1)},
		"3.3":  {Value: 25.0},
		"3.2":  {Value: 36.0},
		"3.5":  {Value: 1.0},
		"3.6":  {Value: 2.0},
		"3.7":  {Value: 30.0}, // 0.030 mg/m³
		"3.8":  {Value: 36.0},
		"3.12": {Value: 7.0},
	}

	// Build 5 aligned hourly buckets:
	// - TVOC & HCHO spike together while PM2.5 stays flat (1..2).
	// - Indoor RH tracks outdoor dew point closely.
	indoorHourly := map[string][]store.Point{
		"tvoc": {
			{TS: base, V: 40},
			{TS: base.Add(time.Hour), V: 60},
			{TS: base.Add(2 * time.Hour), V: 480},
			{TS: base.Add(3 * time.Hour), V: 210},
			{TS: base.Add(4 * time.Hour), V: 45},
		},
		"hcho": {
			{TS: base, V: 25},
			{TS: base.Add(time.Hour), V: 30},
			{TS: base.Add(2 * time.Hour), V: 158},
			{TS: base.Add(3 * time.Hour), V: 80},
			{TS: base.Add(4 * time.Hour), V: 28},
		},
		"pm25": {
			{TS: base, V: 1},
			{TS: base.Add(time.Hour), V: 1},
			{TS: base.Add(2 * time.Hour), V: 2},
			{TS: base.Add(3 * time.Hour), V: 1},
			{TS: base.Add(4 * time.Hour), V: 1},
		},
		"rh": {
			{TS: base, V: 33},
			{TS: base.Add(time.Hour), V: 34},
			{TS: base.Add(2 * time.Hour), V: 36},
			{TS: base.Add(3 * time.Hour), V: 39},
			{TS: base.Add(4 * time.Hour), V: 41},
		},
	}

	out := &weather.Snapshot{
		Location:    weather.Location{City: "Toronto", Region: "Ontario"},
		TempC:       -0.2,
		HasTemp:     true,
		DewPointC:   -4.1,
		HasDewPoint: true,
		RH:          75,
		HasRH:       true,
		Condition:   "Mainly clear",
		PM25:        12.4,
		HasPM25:     true,
		USAQI:       48,
		HasUSAQI:    true,
		Hourly: []weather.HourlyPoint{
			{TS: base, TempC: -3.0, HasTemp: true, DewPointC: -7.0, HasDewPoint: true, RH: 70, HasRH: true, PM25: 9.0, HasPM25: true},
			{TS: base.Add(time.Hour), TempC: -2.0, HasTemp: true, DewPointC: -6.0, HasDewPoint: true, RH: 72, HasRH: true, PM25: 10.0, HasPM25: true},
			{TS: base.Add(2 * time.Hour), TempC: -1.0, HasTemp: true, DewPointC: -4.5, HasDewPoint: true, RH: 74, HasRH: true, PM25: 14.0, HasPM25: true},
			{TS: base.Add(3 * time.Hour), TempC: 0.0, HasTemp: true, DewPointC: -3.0, HasDewPoint: true, RH: 78, HasRH: true, PM25: 12.0, HasPM25: true},
			{TS: base.Add(4 * time.Hour), TempC: 0.5, HasTemp: true, DewPointC: -2.0, HasDewPoint: true, RH: 80, HasRH: true, PM25: 11.0, HasPM25: true},
		},
	}

	corrs := computeCorrelations(props, false, indoorHourly, out, "C")
	hasKindPair := func(kind, substr string) bool {
		for _, c := range corrs {
			if c.Kind == kind && strings.Contains(c.Pair, substr) {
				return true
			}
		}
		return false
	}
	if !hasKindPair("climate", "cold air") {
		t.Fatalf("expected heating-drying climate correlation, got %+v", corrs)
	}
	if !hasKindPair("particles", "PM2.5") {
		t.Fatalf("expected indoor-vs-outdoor PM2.5 filtration correlation, got %+v", corrs)
	}
	if !hasKindPair("hourly", "dew point") {
		t.Fatalf("expected hourly RH vs outdoor dew point correlation, got %+v", corrs)
	}
	if !hasKindPair("indoor_pattern", "TVOC vs HCHO") {
		t.Fatalf("expected TVOC vs HCHO co-movement correlation, got %+v", corrs)
	}
	if !hasKindPair("indoor_pattern", "Gases vs particles") {
		t.Fatalf("expected gases vs particles divergence note, got %+v", corrs)
	}
	// Flat PM2.5 (1..2) must NOT trigger spurious hourly PM2.5 correlation.
	if hasKindPair("hourly", "PM2.5") {
		t.Fatalf("flat indoor PM2.5 should not emit hourly correlation: %+v", corrs)
	}
}

func TestAnalyzeIncludesOutdoorWeatherAndGracefulFallback(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.Lock()
	st.State().Device.Name = "Air Purifier PM20"
	st.State().Props["2.1"] = store.PropSnap{Value: float64(1)}
	st.State().Props["3.3"] = store.PropSnap{Value: 24.0}
	st.State().Props["3.2"] = store.PropSnap{Value: 35.0}
	st.State().Props["3.5"] = store.PropSnap{Value: 1.0}
	st.State().Props["3.8"] = store.PropSnap{Value: 42.0}
	st.Unlock()

	var capturedUserPrompt string
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(b, &req)
		if len(req.Messages) >= 2 {
			capturedUserPrompt = req.Messages[1].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gpt-4.1",
			"choices": []any{map[string]any{
				"message": map[string]any{"content": `{"summary":"Clean indoors despite cool outdoor haze."}`},
			}},
		})
	}))
	defer aiSrv.Close()

	forecastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{
				"time":                 time.Now().Unix(),
				"temperature_2m":       0.5,
				"relative_humidity_2m": 78.0,
				"dew_point_2m":         -2.8,
				"weather_code":         3,
				"wind_speed_10m":       14.0,
			},
		})
	}))
	defer forecastSrv.Close()

	aqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{
				"time":   time.Now().Unix(),
				"us_aqi": 52.0,
				"pm2_5":  13.5,
				"pm10":   18.0,
			},
		})
	}))
	defer aqSrv.Close()

	app := NewApp(config.Config{DataDir: dir, Location: time.UTC, PollInterval: 30 * time.Second}, st, nil, nil)
	app.AI = &ai.Client{Endpoint: aiSrv.URL, HTTP: aiSrv.Client()}
	app.Weather = weather.NewClient(weather.Options{
		ManualCoords:     true,
		Lat:              43.65,
		Lon:              -79.38,
		ForecastEndpoint: forecastSrv.URL,
		AQEndpoint:       aqSrv.URL,
	})
	app.booted.Store(true)
	if err := app.SaveOpenAI(context.Background(), web.OpenAIForm{APIKey: "sk-proj-testkey1234567890abcd", Model: "gpt-4.1"}); err != nil {
		t.Fatal(err)
	}

	rep, err := app.Analyze(context.Background(), web.AIRequest{Scope: "daily", Span: "24h", Force: true})
	if err != nil || rep.Version != ai.DailyPromptVersion {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if !strings.Contains(capturedUserPrompt, `"outdoor"`) || !strings.Contains(capturedUserPrompt, `"Overcast"`) || !strings.Contains(capturedUserPrompt, `"13.5 µg/m³"`) {
		t.Fatalf("expected outdoor context in prompt: %s", capturedUserPrompt)
	}
	if !strings.Contains(capturedUserPrompt, `"correlations"`) || !strings.Contains(capturedUserPrompt, `Indoor vs outdoor PM2.5`) {
		t.Fatalf("expected correlations in prompt: %s", capturedUserPrompt)
	}

	// Graceful fallback: when weather API fails, Analyze still succeeds with indoor readings only.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer deadSrv.Close()
	app.Weather = weather.NewClient(weather.Options{
		ManualCoords:     true,
		Lat:              43.65,
		Lon:              -79.38,
		ForecastEndpoint: deadSrv.URL,
		AQEndpoint:       deadSrv.URL,
	})
	capturedUserPrompt = ""
	if _, err := app.Analyze(context.Background(), web.AIRequest{Scope: "daily", Span: "24h", Force: true}); err != nil {
		t.Fatalf("analyze should succeed when weather fails: %v", err)
	}
	if strings.Contains(capturedUserPrompt, `"outdoor"`) {
		t.Fatalf("expected no outdoor block on weather failure: %s", capturedUserPrompt)
	}
}

func TestOutdoorOverlayAndExtraChartsRender(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	st.Lock()
	st.State().Device.Name = "Air Purifier PM20"
	st.State().Status = "online"
	st.State().Props["2.1"] = store.PropSnap{Value: float64(1)}
	for i := 5; i >= 0; i-- {
		ts := now.Add(-time.Duration(i) * time.Hour)
		pm25 := 2.0
		pm10 := 4.0
		tc := 24.0
		rh := 40.0
		tvoc := 60.0
		_ = st.AppendReading(store.Reading{TS: ts.Unix(), PM25: &pm25, PM10: &pm10, T: &tc, RH: &rh, TVOC: &tvoc})
	}
	st.Unlock()

	times := make([]int64, 0, 7)
	temps := make([]float64, 0, 7)
	rhs := make([]float64, 0, 7)
	dews := make([]float64, 0, 7)
	winds := make([]float64, 0, 7)
	precips := make([]float64, 0, 7)
	pm25s := make([]float64, 0, 7)
	pm10s := make([]float64, 0, 7)
	aqis := make([]float64, 0, 7)
	o3s := make([]float64, 0, 7)
	no2s := make([]float64, 0, 7)
	for i := 6; i >= 0; i-- {
		times = append(times, now.Truncate(time.Hour).Add(-time.Duration(i)*time.Hour).Unix())
		temps = append(temps, 10.0+float64(6-i)*0.5)
		rhs = append(rhs, 70.0+float64(i))
		dews = append(dews, 6.0)
		winds = append(winds, 12.0+float64(i))
		precips = append(precips, 0.2*float64(i%2))
		pm25s = append(pm25s, 11.0+float64(i))
		pm10s = append(pm10s, 18.0+float64(i))
		aqis = append(aqis, 45.0+float64(i))
		o3s = append(o3s, 62.0+float64(i))
		no2s = append(no2s, 18.0+float64(i))
	}

	forecastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{
				"time":                 now.Unix(),
				"temperature_2m":       13.0,
				"relative_humidity_2m": 72.0,
				"dew_point_2m":         8.0,
				"precipitation":        0.0,
				"weather_code":         3,
				"wind_speed_10m":       14.0,
			},
			"hourly": map[string]any{
				"time":                 times,
				"temperature_2m":       temps,
				"relative_humidity_2m": rhs,
				"dew_point_2m":         dews,
				"precipitation":        precips,
				"wind_speed_10m":       winds,
			},
		})
	}))
	defer forecastSrv.Close()

	aqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{
				"time":             now.Unix(),
				"us_aqi":           48.0,
				"pm2_5":            12.0,
				"pm10":             19.0,
				"ozone":            65.0,
				"nitrogen_dioxide": 20.0,
			},
			"hourly": map[string]any{
				"time":             times,
				"us_aqi":           aqis,
				"pm2_5":            pm25s,
				"pm10":             pm10s,
				"ozone":            o3s,
				"nitrogen_dioxide": no2s,
			},
		})
	}))
	defer aqSrv.Close()

	app := NewApp(config.Config{DataDir: dir, Location: time.UTC, PollInterval: 30 * time.Second, WeatherEnabled: true}, st, nil, nil)
	app.Weather = weather.NewClient(weather.Options{
		ManualCoords:     true,
		Lat:              43.65,
		Lon:              -79.38,
		ForecastEndpoint: forecastSrv.URL,
		AQEndpoint:       aqSrv.URL,
	})
	app.booted.Store(true)

	// Default off: only 8 indoor charts.
	snapOff := app.Page("overview", nil)
	if snapOff.ShowOutdoor || len(snapOff.Charts) != 8 {
		t.Fatalf("expected default ShowOutdoor=false and 8 charts, got show=%v len=%d", snapOff.ShowOutdoor, len(snapOff.Charts))
	}

	// Enable outdoor charts via Settings.
	if err := app.Settings(context.Background(), web.SettingsForm{ShowOutdoor: "true"}); err != nil {
		t.Fatal(err)
	}
	snapOn := app.Page("overview", nil)
	if !snapOn.ShowOutdoor || len(snapOn.Charts) != 14 {
		t.Fatalf("expected ShowOutdoor=true and 14 charts (8 indoor + 6 outdoor), got show=%v len=%d", snapOn.ShowOutdoor, len(snapOn.Charts))
	}

	byID := map[string]web.ChartGroup{}
	for _, ch := range snapOn.Charts {
		byID[ch.ID] = ch
	}
	for _, corrID := range []string{"pm25", "pm10", "t", "rh"} {
		ch := byID[corrID]
		if !ch.Overlay || len(ch.Series) != 2 || ch.Series[1].Class != "series-outdoor" || ch.Series[1].Name != "Outside" {
			t.Fatalf("chart %s expected outdoor overlay, got overlay=%v series=%d", corrID, ch.Overlay, len(ch.Series))
		}
	}
	for _, indoorOnly := range []string{"pm1", "aq", "hcho", "tvoc"} {
		if ch := byID[indoorOnly]; ch.Overlay || len(ch.Series) != 1 {
			t.Fatalf("chart %s should stay indoor-only, got overlay=%v series=%d", indoorOnly, ch.Overlay, len(ch.Series))
		}
	}
	for _, outID := range []string{"out_aqi", "out_o3", "out_no2", "out_dew", "out_wind", "out_precip"} {
		if ch, ok := byID[outID]; !ok || !ch.OutdoorOnly || len(ch.Series) != 1 || len(ch.Series[0].Points) < 2 {
			t.Fatalf("outdoor chart %s missing or empty: %+v", outID, ch)
		}
	}

	htmlBytes, err := web.RenderHTML(snapOn)
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	for _, want := range []string{"Outdoor air &amp; weather", "series-outdoor", "outdoor-btn is-on", "US AQI", "Ozone (O₃)", "Dew point", "Wind speed", "Precipitation", "Out"} {
		if !strings.Contains(html, want) {
			t.Fatalf("rendered HTML missing %q", want)
		}
	}
	if strings.Contains(html, "style=") || strings.Contains(html, "<script>") {
		t.Fatal("CSP violation: inline style or script found in outdoor overview HTML")
	}
}
