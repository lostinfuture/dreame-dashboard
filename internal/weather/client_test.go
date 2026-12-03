package weather

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLocationUpdatesOnlyOnIPChange(t *testing.T) {
	dir := t.TempDir()
	var currentIP atomic.Value
	currentIP.Store("203.0.113.10")

	var ipCalls, geoCalls, forecastCalls, aqCalls atomic.Int32

	ipSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ipCalls.Add(1)
		_, _ = w.Write([]byte(currentIP.Load().(string) + "\n"))
	}))
	defer ipSrv.Close()

	geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := geoCalls.Add(1)
		city, lat, lon := "Toronto", 43.6532, -79.3832
		if n > 1 {
			city, lat, lon = "Montreal", 45.5017, -73.5673
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "success",
			"query":       currentIP.Load().(string),
			"city":        city,
			"regionName":  "Ontario",
			"country":     "Canada",
			"countryCode": "CA",
			"lat":         lat,
			"lon":         lon,
			"timezone":    "America/Toronto",
		})
	}))
	defer geoSrv.Close()

	forecastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forecastCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{
				"time":                 1795712400,
				"temperature_2m":       1.5,
				"relative_humidity_2m": 74.0,
				"apparent_temperature": -2.5,
				"dew_point_2m":         -2.7,
				"precipitation":        0.0,
				"weather_code":         2,
				"cloud_cover":          45.0,
				"wind_speed_10m":       12.4,
				"wind_gusts_10m":       21.0,
				"surface_pressure":     1016.2,
			},
			"hourly": map[string]any{
				"time":                 []int64{1795708800, 1795712400},
				"temperature_2m":       []any{1.0, 1.5},
				"relative_humidity_2m": []any{76.0, nil},
				"dew_point_2m":         []any{-2.8, -2.7},
				"precipitation":        []any{0.0, 0.2},
				"weather_code":         []any{2, 61},
				"wind_speed_10m":       []any{10.0, 12.4},
			},
		})
	}))
	defer forecastSrv.Close()

	aqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aqCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{
				"time":             1795712400,
				"us_aqi":           42.0,
				"european_aqi":     29.0,
				"pm2_5":            10.2,
				"pm10":             14.6,
				"ozone":            28.0,
				"nitrogen_dioxide": 16.5,
				"dust":             0.0,
			},
			"hourly": map[string]any{
				"time":             []int64{1795708800, 1795712400},
				"us_aqi":           []any{38.0, 42.0},
				"pm2_5":            []any{9.1, 10.2},
				"pm10":             []any{13.0, nil},
				"ozone":            []any{24.0, 28.0},
				"nitrogen_dioxide": []any{14.0, 16.5},
			},
		})
	}))
	defer aqSrv.Close()

	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	mkClient := func() *Client {
		return NewClient(Options{
			DataDir:          dir,
			IPEndpoint:       ipSrv.URL,
			GeoEndpoint:      geoSrv.URL,
			ForecastEndpoint: forecastSrv.URL,
			AQEndpoint:       aqSrv.URL,
			Now:              func() time.Time { return now },
		})
	}

	// 1. First boot with no saved file: calls ip-api.com once (no separate IP call needed).
	c := mkClient()
	snap, err := c.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if geoCalls.Load() != 1 || ipCalls.Load() != 0 {
		t.Fatalf("first boot geo=%d ip=%d", geoCalls.Load(), ipCalls.Load())
	}
	if snap.Location.Label() != "Toronto, Ontario" || snap.Condition != "Partly cloudy" || !snap.HasPM25 || snap.PM25 != 10.2 {
		t.Fatalf("unexpected snap: %+v", snap)
	}
	if len(snap.Hourly) != 2 || snap.Hourly[1].HasRH || snap.Hourly[1].HasPM10 || !snap.Hourly[1].HasPM25 || !snap.Hourly[1].HasOzone || snap.Hourly[1].Ozone != 28.0 || !snap.Hourly[1].HasNO2 || snap.Hourly[1].NO2 != 16.5 {
		t.Fatalf("null/hourly handling: %+v", snap.Hourly)
	}

	// Saved file must not store the raw IP in plaintext and must have 0600 permissions.
	raw, err := os.ReadFile(filepath.Join(dir, locationFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "203.0.113.10") {
		t.Fatalf("raw IP leaked to disk: %s", raw)
	}
	if fi, err := os.Stat(filepath.Join(dir, locationFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("location file mode=%v err=%v", fi.Mode().Perm(), err)
	}

	// 2. Fresh client instance (simulating restart) with SAME IP: checks IP once, does NOT call ip-api.com.
	now = now.Add(20 * time.Minute)
	c2 := mkClient()
	snap2, err := c2.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ipCalls.Load() != 1 || geoCalls.Load() != 1 {
		t.Fatalf("same IP should not call geo: ip=%d geo=%d", ipCalls.Load(), geoCalls.Load())
	}
	if snap2.Location.City != "Toronto" {
		t.Fatalf("city=%q", snap2.Location.City)
	}

	// 3. Within WeatherTTL (5m later): uses memory cache for both location and Open-Meteo.
	now = now.Add(5 * time.Minute)
	prevF := forecastCalls.Load()
	if _, err := c2.Current(context.Background()); err != nil {
		t.Fatal(err)
	}
	if forecastCalls.Load() != prevF || ipCalls.Load() != 1 || geoCalls.Load() != 1 {
		t.Fatalf("expected cached weather: forecast=%d->%d ip=%d geo=%d", prevF, forecastCalls.Load(), ipCalls.Load(), geoCalls.Load())
	}

	// 4. After IPCheckTTL with SAME IP: checks IP again, still does NOT call ip-api.com.
	now = now.Add(7 * time.Hour)
	if _, err := c2.Current(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ipCalls.Load() != 2 || geoCalls.Load() != 1 {
		t.Fatalf("unchanged IP after TTL should skip geo: ip=%d geo=%d", ipCalls.Load(), geoCalls.Load())
	}

	// 5. After IPCheckTTL with NEW IP: calls ip-api.com and refreshes location + weather.
	currentIP.Store("198.51.100.42")
	now = now.Add(7 * time.Hour)
	snap3, err := c2.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ipCalls.Load() != 3 || geoCalls.Load() != 2 {
		t.Fatalf("changed IP should refresh geo: ip=%d geo=%d", ipCalls.Load(), geoCalls.Load())
	}
	if snap3.Location.City != "Montreal" {
		t.Fatalf("expected updated city Montreal, got %q", snap3.Location.City)
	}
	if aqCalls.Load() == 0 {
		t.Fatal("expected AQ calls")
	}
}

func TestManualCoordsSkipIPAndGeoAndPartialAQFailure(t *testing.T) {
	var ipOrGeo atomic.Int32
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ipOrGeo.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer deadSrv.Close()

	forecastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("latitude") != "40.7128" || r.URL.Query().Get("longitude") != "-74.0060" {
			t.Errorf("unexpected coords: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{"time": 1795712400, "temperature_2m": 12.0, "relative_humidity_2m": 60.0, "weather_code": 0},
		})
	}))
	defer forecastSrv.Close()

	c := NewClient(Options{
		ManualCoords:     true,
		Lat:              40.7128,
		Lon:              -74.0060,
		IPEndpoint:       deadSrv.URL,
		GeoEndpoint:      deadSrv.URL,
		ForecastEndpoint: forecastSrv.URL,
		AQEndpoint:       deadSrv.URL, // AQ returns 500; weather should still succeed!
	})
	snap, err := c.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.HasTemp || snap.TempC != 12.0 || snap.Condition != "Clear sky" || snap.HasPM25 {
		t.Fatalf("unexpected partial snap: %+v", snap)
	}
	if ipOrGeo.Load() != 1 { // only AQ hit deadSrv; IP and Geo must not be called
		t.Fatalf("expected only AQ to hit deadSrv, got %d", ipOrGeo.Load())
	}
}

func TestHistorySpanTiers(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Query().Get("past_days"))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{"time": 1795712400, "temperature_2m": 5.0},
		})
	}))
	defer srv.Close()

	c := NewClient(Options{
		ManualCoords:     true,
		Lat:              43.65,
		Lon:              -79.38,
		ForecastEndpoint: srv.URL,
		AQEndpoint:       srv.URL,
	})
	if _, err := c.History(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if _, err := c.History(context.Background(), 7); err != nil { // cached
		t.Fatal(err)
	}
	if _, err := c.History(context.Background(), 30); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	if len(got) != 4 { // 2 calls for 7d (forecast+aq) + 2 calls for 30d
		t.Fatalf("expected 4 calls across 7d and 30d tiers, got %v", got)
	}
}

func TestPartialSnapshotExpiresQuickly(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var failForecast atomic.Bool
	failForecast.Store(true)
	var forecastHits atomic.Int32

	forecastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forecastHits.Add(1)
		if failForecast.Load() {
			http.Error(w, "slow", http.StatusGatewayTimeout)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{"time": now.Unix(), "temperature_2m": 8.0},
		})
	}))
	defer forecastSrv.Close()

	aqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{"time": now.Unix(), "pm2_5": 5.0},
		})
	}))
	defer aqSrv.Close()

	c := NewClient(Options{
		ManualCoords:     true,
		Lat:              43.65,
		Lon:              -79.38,
		ForecastEndpoint: forecastSrv.URL,
		AQEndpoint:       aqSrv.URL,
		Now:              func() time.Time { return now },
	})

	snap1, err := c.History(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if snap1.HasTemp || !snap1.HasPM25 {
		t.Fatalf("expected partial snap without temp, got %+v", snap1)
	}

	// Within 2m partial TTL it reuses the cached partial snapshot.
	now = now.Add(time.Minute)
	failForecast.Store(false)
	if _, err := c.History(context.Background(), 30); err != nil {
		t.Fatal(err)
	}
	if forecastHits.Load() != 1 {
		t.Fatalf("expected cached partial snap within 2m, got %d hits", forecastHits.Load())
	}

	// After 2m (well before the 60m full 30d TTL) it retries and recovers full data.
	now = now.Add(2 * time.Minute)
	snap2, err := c.History(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if !snap2.HasTemp || snap2.TempC != 8.0 || !snap2.HasPM25 {
		t.Fatalf("expected recovered full snap, got %+v", snap2)
	}
	if forecastHits.Load() != 2 {
		t.Fatalf("expected retry after partial TTL, got %d hits", forecastHits.Load())
	}
}
