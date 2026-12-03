// Package weather resolves approximate outdoor location (only when the public
// egress IP changes) and fetches current and hourly outdoor weather and air
// quality from Open-Meteo.
package weather

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dreame-dashboard/internal/filex"
	"dreame-dashboard/internal/logx"
)

const (
	defaultIPEndpoint       = "https://api.ipify.org"
	defaultIPFallback       = "https://checkip.amazonaws.com"
	defaultGeoEndpoint      = "http://ip-api.com/json/?fields=status,message,country,countryCode,region,regionName,city,lat,lon,timezone,query"
	defaultForecastEndpoint = "https://api.open-meteo.com/v1/forecast"
	defaultAQEndpoint       = "https://air-quality-api.open-meteo.com/v1/air-quality"

	locationFile        = "weather_location.json"
	defaultIPCheckTTL   = 6 * time.Hour
	defaultIPRetryWait  = 15 * time.Minute
	defaultWeatherTTL   = 15 * time.Minute
	defaultWeekTTL      = 30 * time.Minute
	defaultMonthTTL     = 60 * time.Minute
	defaultPartialTTL   = 2 * time.Minute
	defaultFallbackMax  = 2 * time.Hour
	defaultHTTPTimeout  = 12 * time.Second
	maxResponseBytes    = 2 << 20
	maxIPResponseBytes  = 256
	maxGeoResponseBytes = 16 << 10
)

// Location is the persisted approximate coordinates and place name.
// Only the SHA-256 hash of the egress IP is written to disk.
type Location struct {
	IPHash      string  `json:"ip_hash,omitempty"`
	Lat         float64 `json:"lat"`
	Lon         float64 `json:"lon"`
	City        string  `json:"city,omitempty"`
	Region      string  `json:"region,omitempty"`
	Country     string  `json:"country,omitempty"`
	CountryCode string  `json:"country_code,omitempty"`
	Timezone    string  `json:"timezone,omitempty"`
	UpdatedAt   int64   `json:"updated_at,omitempty"`
	Manual      bool    `json:"-"`
}

// Label formats a compact human-readable place name.
func (l Location) Label() string {
	var parts []string
	if strings.TrimSpace(l.City) != "" {
		parts = append(parts, strings.TrimSpace(l.City))
	}
	if strings.TrimSpace(l.Region) != "" && !strings.EqualFold(l.Region, l.City) {
		parts = append(parts, strings.TrimSpace(l.Region))
	} else if strings.TrimSpace(l.CountryCode) != "" && len(parts) > 0 {
		parts = append(parts, strings.TrimSpace(l.CountryCode))
	}
	if len(parts) == 0 && strings.TrimSpace(l.Country) != "" {
		parts = append(parts, strings.TrimSpace(l.Country))
	}
	return strings.Join(parts, ", ")
}

// HourlyPoint is one UTC-aligned hourly outdoor weather and air-quality sample.
type HourlyPoint struct {
	TS          time.Time
	TempC       float64
	HasTemp     bool
	RH          float64
	HasRH       bool
	DewPointC   float64
	HasDewPoint bool
	PrecipMM    float64
	HasPrecip   bool
	WindKmh     float64
	HasWind     bool
	WeatherCode int
	HasCode     bool
	PM25        float64
	HasPM25     bool
	PM10        float64
	HasPM10     bool
	USAQI       float64
	HasUSAQI    bool
	Ozone       float64
	HasOzone    bool
	NO2         float64
	HasNO2      bool
}

// Snapshot holds current and recent hourly outdoor weather and air quality.
type Snapshot struct {
	Location    Location
	FetchedAt   time.Time
	TempC       float64
	HasTemp     bool
	FeelsLikeC  float64
	HasFeels    bool
	DewPointC   float64
	HasDewPoint bool
	RH          float64
	HasRH       bool
	PrecipMM    float64
	HasPrecip   bool
	CloudPct    float64
	HasCloud    bool
	WindKmh     float64
	HasWind     bool
	GustKmh     float64
	HasGust     bool
	PressureHPa float64
	HasPressure bool
	WeatherCode int
	HasCode     bool
	Condition   string

	PM25     float64
	HasPM25  bool
	PM10     float64
	HasPM10  bool
	USAQI    float64
	HasUSAQI bool
	EUAQI    float64
	HasEUAQI bool
	Ozone    float64
	HasOzone bool
	NO2      float64
	HasNO2   bool
	Dust     float64
	HasDust  bool

	Hourly []HourlyPoint
}

// Options configures a weather Client.
type Options struct {
	DataDir          string
	ManualCoords     bool
	Lat              float64
	Lon              float64
	IPEndpoint       string
	IPFallback       string
	GeoEndpoint      string
	ForecastEndpoint string
	AQEndpoint       string
	HTTP             *http.Client
	Now              func() time.Time
	IPCheckTTL       time.Duration
	WeatherTTL       time.Duration
}

// Client fetches IP-change-gated location and Open-Meteo outdoor context.
type cachedSnap struct {
	snap    Snapshot
	partial bool
}

type Client struct {
	dataDir          string
	manualCoords     bool
	manualLat        float64
	manualLon        float64
	ipEndpoint       string
	ipFallback       string
	geoEndpoint      string
	forecastEndpoint string
	aqEndpoint       string
	httpClient       *http.Client
	nowFn            func() time.Time
	ipCheckTTL       time.Duration
	weatherTTL       time.Duration

	mu           sync.Mutex
	loc          *Location
	lastIPCheck  time.Time
	ipRetryAfter time.Time
	snaps        map[int]*cachedSnap
}

// NewClient creates a weather client and loads any persisted location from DataDir.
func NewClient(opts Options) *Client {
	c := &Client{
		dataDir:          opts.DataDir,
		manualCoords:     opts.ManualCoords,
		manualLat:        opts.Lat,
		manualLon:        opts.Lon,
		ipEndpoint:       nonEmpty(opts.IPEndpoint, defaultIPEndpoint),
		ipFallback:       opts.IPFallback,
		geoEndpoint:      nonEmpty(opts.GeoEndpoint, defaultGeoEndpoint),
		forecastEndpoint: nonEmpty(opts.ForecastEndpoint, defaultForecastEndpoint),
		aqEndpoint:       nonEmpty(opts.AQEndpoint, defaultAQEndpoint),
		httpClient:       opts.HTTP,
		nowFn:            opts.Now,
		ipCheckTTL:       opts.IPCheckTTL,
		weatherTTL:       opts.WeatherTTL,
		snaps:            map[int]*cachedSnap{},
	}
	if opts.IPEndpoint == "" && opts.IPFallback == "" {
		c.ipFallback = defaultIPFallback
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if c.nowFn == nil {
		c.nowFn = time.Now
	}
	if c.ipCheckTTL <= 0 {
		c.ipCheckTTL = defaultIPCheckTTL
	}
	if c.weatherTTL <= 0 {
		c.weatherTTL = defaultWeatherTTL
	}
	if !c.manualCoords {
		c.loadLocation()
	}
	return c
}

// Current returns a fresh (or cached) outdoor weather and air-quality snapshot covering the past day.
func (c *Client) Current(ctx context.Context) (Snapshot, error) {
	return c.History(ctx, 1)
}

// History returns an outdoor weather and air-quality snapshot covering at least pastDays (bucketed to 1, 7, or 30 days).
func (c *Client) History(ctx context.Context, pastDays int) (Snapshot, error) {
	if c == nil {
		return Snapshot{}, errors.New("weather client unavailable")
	}
	tier := historyTier(pastDays)
	loc, changed, err := c.resolveLocation(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	now := c.nowFn()
	ttl := c.ttlFor(tier)
	c.mu.Lock()
	cached := c.snaps[tier]
	if !changed && cached != nil {
		effTTL := ttl
		if cached.partial && defaultPartialTTL < effTTL {
			effTTL = defaultPartialTTL
		}
		if now.Sub(cached.snap.FetchedAt) < effTTL {
			out := cached.snap
			c.mu.Unlock()
			return out, nil
		}
	}
	c.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()

	var (
		wg          sync.WaitGroup
		forecastRes forecastPayload
		forecastErr error
		aqRes       aqPayload
		aqErr       error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		forecastRes, forecastErr = c.fetchForecast(fetchCtx, loc.Lat, loc.Lon, tier)
	}()
	go func() {
		defer wg.Done()
		aqRes, aqErr = c.fetchAQ(fetchCtx, loc.Lat, loc.Lon, tier)
	}()
	wg.Wait()

	if forecastErr != nil && aqErr != nil {
		c.mu.Lock()
		fallback := c.snaps[tier]
		c.mu.Unlock()
		if !changed && fallback != nil && now.Sub(fallback.snap.FetchedAt) <= defaultFallbackMax {
			return fallback.snap, nil
		}
		return Snapshot{}, forecastErr
	}
	if forecastErr != nil {
		logx.Warn("weather", "open-meteo forecast failed", "err", forecastErr.Error())
	}
	if aqErr != nil {
		logx.Warn("weather", "open-meteo air-quality failed", "err", aqErr.Error())
	}

	partial := forecastErr != nil || aqErr != nil
	snap := mergeOpenMeteo(loc, now, forecastRes, forecastErr == nil, aqRes, aqErr == nil)
	c.mu.Lock()
	if c.snaps == nil {
		c.snaps = map[int]*cachedSnap{}
	}
	c.snaps[tier] = &cachedSnap{snap: snap, partial: partial}
	c.mu.Unlock()
	return snap, nil
}

func historyTier(pastDays int) int {
	switch {
	case pastDays <= 1:
		return 1
	case pastDays <= 7:
		return 7
	default:
		return 30
	}
}

func (c *Client) ttlFor(tier int) time.Duration {
	switch tier {
	case 30:
		if c.weatherTTL > defaultMonthTTL {
			return c.weatherTTL
		}
		return defaultMonthTTL
	case 7:
		if c.weatherTTL > defaultWeekTTL {
			return c.weatherTTL
		}
		return defaultWeekTTL
	default:
		return c.weatherTTL
	}
}

func (c *Client) resolveLocation(ctx context.Context) (Location, bool, error) {
	if c.manualCoords {
		return Location{Lat: c.manualLat, Lon: c.manualLon, Manual: true}, false, nil
	}
	now := c.nowFn()
	c.mu.Lock()
	saved := c.loc
	lastCheck := c.lastIPCheck
	retryAfter := c.ipRetryAfter
	c.mu.Unlock()

	// If we have a persisted location and checked the egress IP recently, reuse it directly.
	if saved != nil && saved.IPHash != "" && !lastCheck.IsZero() && now.Sub(lastCheck) < c.ipCheckTTL {
		return *saved, false, nil
	}
	// If the IP check recently failed transiently, reuse the persisted location until backoff expires.
	if saved != nil && saved.IPHash != "" && now.Before(retryAfter) {
		return *saved, false, nil
	}

	// On first boot with no saved location, query ip-api.com directly (it returns query + coordinates together).
	if saved == nil || saved.IPHash == "" {
		loc, err := c.fetchGeo(ctx)
		if err != nil {
			c.mu.Lock()
			c.ipRetryAfter = now.Add(defaultIPRetryWait)
			c.mu.Unlock()
			return Location{}, false, err
		}
		c.storeLocation(loc, now)
		logx.Info("weather", "location resolved", "place", loc.Label())
		return loc, true, nil
	}

	// Saved location exists: check lightweight public IP endpoint and only hit ip-api.com if IP changed.
	ip, err := c.fetchPublicIP(ctx)
	if err != nil {
		logx.Warn("weather", "public ip check failed; keeping saved location", "err", err.Error())
		c.mu.Lock()
		c.ipRetryAfter = now.Add(defaultIPRetryWait)
		c.mu.Unlock()
		return *saved, false, nil
	}
	ipHash := hashIP(ip)
	if ipHash == saved.IPHash {
		c.mu.Lock()
		c.lastIPCheck = now
		c.ipRetryAfter = time.Time{}
		c.mu.Unlock()
		return *saved, false, nil
	}

	// Egress IP changed: refresh coordinates from ip-api.com.
	loc, err := c.fetchGeo(ctx)
	if err != nil {
		logx.Warn("weather", "ip changed but geolocation lookup failed; keeping previous location", "err", err.Error())
		c.mu.Lock()
		c.ipRetryAfter = now.Add(defaultIPRetryWait)
		c.mu.Unlock()
		return *saved, false, nil
	}
	if loc.IPHash == "" {
		loc.IPHash = ipHash
	}
	c.storeLocation(loc, now)
	logx.Info("weather", "location updated after ip change", "place", loc.Label())
	return loc, true, nil
}

func (c *Client) storeLocation(loc Location, now time.Time) {
	loc.UpdatedAt = now.Unix()
	c.mu.Lock()
	c.loc = &loc
	c.lastIPCheck = now
	c.ipRetryAfter = time.Time{}
	c.snaps = map[int]*cachedSnap{}
	c.mu.Unlock()
	if c.dataDir == "" {
		return
	}
	b, err := json.MarshalIndent(loc, "", "  ")
	if err != nil {
		return
	}
	if err := filex.WriteAtomic(filepath.Join(c.dataDir, locationFile), append(b, '\n')); err != nil {
		logx.Warn("weather", "location save failed", "err", err.Error())
	}
}

func (c *Client) loadLocation() {
	if c.dataDir == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(c.dataDir, locationFile))
	if err != nil {
		return
	}
	var loc Location
	if json.Unmarshal(b, &loc) != nil {
		return
	}
	if loc.IPHash == "" || (loc.Lat == 0 && loc.Lon == 0) {
		return
	}
	c.loc = &loc
}

func (c *Client) fetchPublicIP(ctx context.Context) (string, error) {
	ip, err := c.getIPFrom(ctx, c.ipEndpoint)
	if err == nil {
		return ip, nil
	}
	if c.ipFallback != "" && c.ipFallback != c.ipEndpoint {
		if ip2, err2 := c.getIPFrom(ctx, c.ipFallback); err2 == nil {
			return ip2, nil
		}
	}
	return "", err
}

func (c *Client) getIPFrom(ctx context.Context, endpoint string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "dreame-dashboard")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ip check http %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxIPResponseBytes))
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(string(b))
	if net.ParseIP(ip) == nil {
		return "", errors.New("invalid public ip response")
	}
	return ip, nil
}

func (c *Client) fetchGeo(ctx context.Context) (Location, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.geoEndpoint, nil)
	if err != nil {
		return Location{}, err
	}
	req.Header.Set("User-Agent", "dreame-dashboard")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Location{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Location{}, fmt.Errorf("ip-api http %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxGeoResponseBytes))
	if err != nil {
		return Location{}, err
	}
	var raw struct {
		Status      string  `json:"status"`
		Message     string  `json:"message"`
		Query       string  `json:"query"`
		Country     string  `json:"country"`
		CountryCode string  `json:"countryCode"`
		RegionName  string  `json:"regionName"`
		City        string  `json:"city"`
		Lat         float64 `json:"lat"`
		Lon         float64 `json:"lon"`
		Timezone    string  `json:"timezone"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return Location{}, err
	}
	if raw.Status != "success" {
		if raw.Message != "" {
			return Location{}, fmt.Errorf("ip-api: %s", raw.Message)
		}
		return Location{}, fmt.Errorf("ip-api status %q", raw.Status)
	}
	if raw.Lat < -90 || raw.Lat > 90 || raw.Lon < -180 || raw.Lon > 180 || (raw.Lat == 0 && raw.Lon == 0) {
		return Location{}, errors.New("ip-api returned invalid coordinates")
	}
	loc := Location{
		Lat:         raw.Lat,
		Lon:         raw.Lon,
		City:        strings.TrimSpace(raw.City),
		Region:      strings.TrimSpace(raw.RegionName),
		Country:     strings.TrimSpace(raw.Country),
		CountryCode: strings.TrimSpace(raw.CountryCode),
		Timezone:    strings.TrimSpace(raw.Timezone),
	}
	if q := strings.TrimSpace(raw.Query); q != "" {
		loc.IPHash = hashIP(q)
	}
	return loc, nil
}

type forecastPayload struct {
	Current struct {
		Time          int64    `json:"time"`
		TempC         *float64 `json:"temperature_2m"`
		RH            *float64 `json:"relative_humidity_2m"`
		FeelsLikeC    *float64 `json:"apparent_temperature"`
		DewPointC     *float64 `json:"dew_point_2m"`
		PrecipMM      *float64 `json:"precipitation"`
		WeatherCode   *int     `json:"weather_code"`
		CloudPct      *float64 `json:"cloud_cover"`
		WindKmh       *float64 `json:"wind_speed_10m"`
		GustKmh       *float64 `json:"wind_gusts_10m"`
		SurfacePressH *float64 `json:"surface_pressure"`
	} `json:"current"`
	Hourly struct {
		Time        []int64    `json:"time"`
		TempC       []*float64 `json:"temperature_2m"`
		RH          []*float64 `json:"relative_humidity_2m"`
		DewPointC   []*float64 `json:"dew_point_2m"`
		PrecipMM    []*float64 `json:"precipitation"`
		WeatherCode []*int     `json:"weather_code"`
		WindKmh     []*float64 `json:"wind_speed_10m"`
	} `json:"hourly"`
}

type aqPayload struct {
	Current struct {
		Time  int64    `json:"time"`
		USAQI *float64 `json:"us_aqi"`
		EUAQI *float64 `json:"european_aqi"`
		PM25  *float64 `json:"pm2_5"`
		PM10  *float64 `json:"pm10"`
		Ozone *float64 `json:"ozone"`
		NO2   *float64 `json:"nitrogen_dioxide"`
		Dust  *float64 `json:"dust"`
	} `json:"current"`
	Hourly struct {
		Time  []int64    `json:"time"`
		USAQI []*float64 `json:"us_aqi"`
		PM25  []*float64 `json:"pm2_5"`
		PM10  []*float64 `json:"pm10"`
		Ozone []*float64 `json:"ozone"`
		NO2   []*float64 `json:"nitrogen_dioxide"`
	} `json:"hourly"`
}

func (c *Client) fetchForecast(ctx context.Context, lat, lon float64, pastDays int) (forecastPayload, error) {
	q := url.Values{}
	q.Set("latitude", strconv.FormatFloat(lat, 'f', 4, 64))
	q.Set("longitude", strconv.FormatFloat(lon, 'f', 4, 64))
	q.Set("current", "temperature_2m,relative_humidity_2m,apparent_temperature,dew_point_2m,precipitation,weather_code,cloud_cover,wind_speed_10m,wind_gusts_10m,surface_pressure")
	q.Set("hourly", "temperature_2m,relative_humidity_2m,dew_point_2m,precipitation,weather_code,wind_speed_10m")
	q.Set("past_days", strconv.Itoa(pastDays))
	q.Set("forecast_days", "1")
	q.Set("timeformat", "unixtime")
	q.Set("timezone", "UTC")

	var out forecastPayload
	if err := c.getJSON(ctx, c.forecastEndpoint+"?"+q.Encode(), &out); err != nil {
		return forecastPayload{}, err
	}
	return out, nil
}

func (c *Client) fetchAQ(ctx context.Context, lat, lon float64, pastDays int) (aqPayload, error) {
	q := url.Values{}
	q.Set("latitude", strconv.FormatFloat(lat, 'f', 4, 64))
	q.Set("longitude", strconv.FormatFloat(lon, 'f', 4, 64))
	q.Set("current", "us_aqi,european_aqi,pm2_5,pm10,ozone,nitrogen_dioxide,dust")
	q.Set("hourly", "us_aqi,pm2_5,pm10,ozone,nitrogen_dioxide")
	q.Set("past_days", strconv.Itoa(pastDays))
	q.Set("forecast_days", "1")
	q.Set("timeformat", "unixtime")
	q.Set("timezone", "UTC")

	var out aqPayload
	if err := c.getJSON(ctx, c.aqEndpoint+"?"+q.Encode(), &out); err != nil {
		return aqPayload{}, err
	}
	return out, nil
}

func (c *Client) getJSON(ctx context.Context, target string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "dreame-dashboard")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dest)
}

func mergeOpenMeteo(loc Location, now time.Time, f forecastPayload, hasF bool, a aqPayload, hasA bool) Snapshot {
	s := Snapshot{Location: loc, FetchedAt: now}
	byTS := map[int64]*HourlyPoint{}
	get := func(ts int64) *HourlyPoint {
		p, ok := byTS[ts]
		if !ok {
			p = &HourlyPoint{TS: time.Unix(ts, 0).UTC()}
			byTS[ts] = p
		}
		return p
	}
	if hasF {
		if f.Current.TempC != nil {
			s.TempC, s.HasTemp = *f.Current.TempC, true
		}
		if f.Current.FeelsLikeC != nil {
			s.FeelsLikeC, s.HasFeels = *f.Current.FeelsLikeC, true
		}
		if f.Current.DewPointC != nil {
			s.DewPointC, s.HasDewPoint = *f.Current.DewPointC, true
		}
		if f.Current.RH != nil {
			s.RH, s.HasRH = *f.Current.RH, true
		}
		if f.Current.PrecipMM != nil {
			s.PrecipMM, s.HasPrecip = *f.Current.PrecipMM, true
		}
		if f.Current.CloudPct != nil {
			s.CloudPct, s.HasCloud = *f.Current.CloudPct, true
		}
		if f.Current.WindKmh != nil {
			s.WindKmh, s.HasWind = *f.Current.WindKmh, true
		}
		if f.Current.GustKmh != nil {
			s.GustKmh, s.HasGust = *f.Current.GustKmh, true
		}
		if f.Current.SurfacePressH != nil {
			s.PressureHPa, s.HasPressure = *f.Current.SurfacePressH, true
		}
		if f.Current.WeatherCode != nil {
			s.WeatherCode, s.HasCode = *f.Current.WeatherCode, true
			s.Condition = ConditionText(*f.Current.WeatherCode)
		}
		for i, ts := range f.Hourly.Time {
			p := get(ts)
			if i < len(f.Hourly.TempC) && f.Hourly.TempC[i] != nil {
				p.TempC, p.HasTemp = *f.Hourly.TempC[i], true
			}
			if i < len(f.Hourly.RH) && f.Hourly.RH[i] != nil {
				p.RH, p.HasRH = *f.Hourly.RH[i], true
			}
			if i < len(f.Hourly.DewPointC) && f.Hourly.DewPointC[i] != nil {
				p.DewPointC, p.HasDewPoint = *f.Hourly.DewPointC[i], true
			}
			if i < len(f.Hourly.PrecipMM) && f.Hourly.PrecipMM[i] != nil {
				p.PrecipMM, p.HasPrecip = *f.Hourly.PrecipMM[i], true
			}
			if i < len(f.Hourly.WindKmh) && f.Hourly.WindKmh[i] != nil {
				p.WindKmh, p.HasWind = *f.Hourly.WindKmh[i], true
			}
			if i < len(f.Hourly.WeatherCode) && f.Hourly.WeatherCode[i] != nil {
				p.WeatherCode, p.HasCode = *f.Hourly.WeatherCode[i], true
			}
		}
	}
	if hasA {
		if a.Current.PM25 != nil {
			s.PM25, s.HasPM25 = *a.Current.PM25, true
		}
		if a.Current.PM10 != nil {
			s.PM10, s.HasPM10 = *a.Current.PM10, true
		}
		if a.Current.USAQI != nil {
			s.USAQI, s.HasUSAQI = *a.Current.USAQI, true
		}
		if a.Current.EUAQI != nil {
			s.EUAQI, s.HasEUAQI = *a.Current.EUAQI, true
		}
		if a.Current.Ozone != nil {
			s.Ozone, s.HasOzone = *a.Current.Ozone, true
		}
		if a.Current.NO2 != nil {
			s.NO2, s.HasNO2 = *a.Current.NO2, true
		}
		if a.Current.Dust != nil {
			s.Dust, s.HasDust = *a.Current.Dust, true
		}
		for i, ts := range a.Hourly.Time {
			p := get(ts)
			if i < len(a.Hourly.PM25) && a.Hourly.PM25[i] != nil {
				p.PM25, p.HasPM25 = *a.Hourly.PM25[i], true
			}
			if i < len(a.Hourly.PM10) && a.Hourly.PM10[i] != nil {
				p.PM10, p.HasPM10 = *a.Hourly.PM10[i], true
			}
			if i < len(a.Hourly.USAQI) && a.Hourly.USAQI[i] != nil {
				p.USAQI, p.HasUSAQI = *a.Hourly.USAQI[i], true
			}
			if i < len(a.Hourly.Ozone) && a.Hourly.Ozone[i] != nil {
				p.Ozone, p.HasOzone = *a.Hourly.Ozone[i], true
			}
			if i < len(a.Hourly.NO2) && a.Hourly.NO2[i] != nil {
				p.NO2, p.HasNO2 = *a.Hourly.NO2[i], true
			}
		}
	}
	if len(byTS) > 0 {
		keys := make([]int64, 0, len(byTS))
		for k := range byTS {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		s.Hourly = make([]HourlyPoint, 0, len(keys))
		for _, k := range keys {
			s.Hourly = append(s.Hourly, *byTS[k])
		}
	}
	return s
}

func hashIP(ip string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(ip)))
	return hex.EncodeToString(sum[:])
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
