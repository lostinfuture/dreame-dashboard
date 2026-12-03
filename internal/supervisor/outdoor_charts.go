package supervisor

import (
	"context"
	"strings"
	"time"

	"dreame-dashboard/internal/logx"
	"dreame-dashboard/internal/weather"
	"dreame-dashboard/internal/web"
)

func spanWindow(now time.Time, span string) (time.Time, int) {
	switch span {
	case "24h":
		return now.Add(-24 * time.Hour), 1
	case "7d":
		return now.Add(-7 * 24 * time.Hour), 7
	case "30d":
		return now.Add(-30 * 24 * time.Hour), 30
	default:
		return now.Add(-6 * time.Hour), 1
	}
}

func (a *App) fetchOutdoorForSpan(ctx context.Context, span string) *weather.Snapshot {
	if a.Weather == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, pastDays := spanWindow(time.Now(), span)
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	snap, err := a.Weather.History(wctx, pastDays)
	if err != nil {
		logx.Warn("weather", "outdoor chart history unavailable", "span", span, "err", err.Error())
		return nil
	}
	return &snap
}

func outdoorSummaryLine(out *weather.Snapshot, unit string) string {
	if out == nil {
		return ""
	}
	var parts []string
	if out.Condition != "" {
		parts = append(parts, out.Condition)
	}
	if out.HasTemp {
		t := out.TempC
		u := "°C"
		if unit == "F" {
			t = t*9/5 + 32
			u = "°F"
		}
		parts = append(parts, fmtNum(t)+" "+u)
	}
	if out.HasUSAQI {
		parts = append(parts, "US AQI "+fmtNum(out.USAQI)+" ("+weather.USAQICategory(out.USAQI)+")")
	}
	return strings.Join(parts, " · ")
}

func attachOutdoorCharts(indoor []web.ChartGroup, out *weather.Snapshot, now time.Time, span, unit string) []web.ChartGroup {
	if out == nil {
		return indoor
	}
	from, _ := spanWindow(now, span)
	tu := "°C"
	convTemp := func(c float64) float64 { return c }
	if unit == "F" {
		tu = "°F"
		convTemp = func(c float64) float64 { return c*9/5 + 32 }
	}
	liveCur := span == "6h" || span == "24h"

	pm25Out := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.PM25, p.HasPM25 },
		out.PM25, out.HasPM25 && liveCur)
	pm10Out := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.PM10, p.HasPM10 },
		out.PM10, out.HasPM10 && liveCur)
	tempOut := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) {
			if !p.HasTemp {
				return 0, false
			}
			return convTemp(p.TempC), true
		},
		convTemp(out.TempC), out.HasTemp && liveCur)
	rhOut := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.RH, p.HasRH },
		out.RH, out.HasRH && liveCur)

	overlayByID := map[string][]web.Sample{
		"pm25": pm25Out,
		"pm10": pm10Out,
		"t":    tempOut,
		"rh":   rhOut,
	}

	outGroups := make([]web.ChartGroup, 0, len(indoor)+6)
	for _, g := range indoor {
		if pts := overlayByID[g.ID]; len(pts) >= 2 && len(g.Series) == 1 {
			g.Overlay = true
			g.Series = append(g.Series, web.Series{
				Name:   "Outside",
				Unit:   g.Series[0].Unit,
				Class:  "series-outdoor",
				Fill:   false,
				Points: pts,
			})
		}
		outGroups = append(outGroups, g)
	}

	aqiOut := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.USAQI, p.HasUSAQI },
		out.USAQI, out.HasUSAQI && liveCur)
	o3Out := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.Ozone, p.HasOzone },
		out.Ozone, out.HasOzone && liveCur)
	no2Out := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.NO2, p.HasNO2 },
		out.NO2, out.HasNO2 && liveCur)
	dewOut := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) {
			if !p.HasDewPoint {
				return 0, false
			}
			return convTemp(p.DewPointC), true
		},
		convTemp(out.DewPointC), out.HasDewPoint && liveCur)
	windOut := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.WindKmh, p.HasWind },
		out.WindKmh, out.HasWind && liveCur)
	precipOut := extractOutdoorSeries(out.Hourly, from, now,
		func(p weather.HourlyPoint) (float64, bool) { return p.PrecipMM, p.HasPrecip },
		out.PrecipMM, out.HasPrecip && liveCur)

	outCard := func(id, title, class, u string, floorZero bool, pts []web.Sample) web.ChartGroup {
		return web.ChartGroup{
			ID:          id,
			Title:       title,
			OutdoorOnly: true,
			Series: []web.Series{{
				Name:      title,
				Unit:      u,
				Class:     class,
				Fill:      true,
				FloorZero: floorZero,
				Points:    pts,
			}},
		}
	}

	outGroups = append(outGroups,
		outCard("out_aqi", "US AQI", "series-a", "", false, aqiOut),
		outCard("out_o3", "Ozone (O₃)", "series-a", "µg/m³", false, o3Out),
		outCard("out_no2", "NO₂", "series-a", "µg/m³", false, no2Out),
		outCard("out_dew", "Dew point", "series-2", tu, false, dewOut),
		outCard("out_wind", "Wind speed", "series-2", "km/h", true, windOut),
		outCard("out_precip", "Precipitation", "series-2", "mm", true, precipOut),
	)
	return outGroups
}

func extractOutdoorSeries(hourly []weather.HourlyPoint, from, now time.Time, pick func(weather.HourlyPoint) (float64, bool), curVal float64, hasCur bool) []web.Sample {
	type rawPt struct {
		ts time.Time
		v  float64
	}
	var before *rawPt
	var inside []rawPt
	for _, hp := range hourly {
		v, ok := pick(hp)
		if !ok {
			continue
		}
		if hp.TS.Before(from) {
			cp := rawPt{ts: hp.TS, v: v}
			before = &cp
			continue
		}
		if hp.TS.After(now) {
			continue
		}
		inside = append(inside, rawPt{ts: hp.TS, v: v})
	}

	var out []web.Sample
	// Linearly anchor the left boundary at `from` when we have bracketing hourly points.
	if before != nil && len(inside) > 0 && inside[0].ts.After(from) {
		spanSec := inside[0].ts.Sub(before.ts).Seconds()
		if spanSec > 0 && spanSec <= 2*3600 {
			frac := from.Sub(before.ts).Seconds() / spanSec
			interp := before.v + frac*(inside[0].v-before.v)
			out = append(out, web.Sample{TS: from, V: interp})
		}
	}
	for _, pt := range inside {
		out = append(out, web.Sample{TS: pt.ts, V: pt.v})
	}
	// Anchor the right edge with Open-Meteo's fresh current reading for short spans.
	if hasCur && (len(out) == 0 || now.Sub(out[len(out)-1].TS) >= 5*time.Minute) {
		out = append(out, web.Sample{TS: now, V: curVal})
	}
	if len(out) <= 360 {
		return out
	}
	// Downsample 30-day hourly series evenly to <=360 points for compact SVG/JSON payloads.
	step := (len(out) + 359) / 360
	slim := make([]web.Sample, 0, len(out)/step+2)
	for i := 0; i < len(out); i += step {
		slim = append(slim, out[i])
	}
	if last := out[len(out)-1]; slim[len(slim)-1].TS != last.TS {
		slim = append(slim, last)
	}
	return slim
}
