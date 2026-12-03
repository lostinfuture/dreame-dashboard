package supervisor

import (
	"fmt"
	"math"
	"time"

	"dreame-dashboard/internal/ai"
	"dreame-dashboard/internal/store"
	"dreame-dashboard/internal/weather"
)

func buildOutdoorContext(snap *weather.Snapshot, from, now time.Time, loc *time.Location, tempUnit string) *ai.OutdoorContext {
	if snap == nil {
		return nil
	}
	if loc == nil {
		loc = time.UTC
	}
	tu := "°C"
	convTemp := func(c float64) float64 { return c }
	if tempUnit == "F" {
		tu = "°F"
		convTemp = func(c float64) float64 { return c*9/5 + 32 }
	}
	out := &ai.OutdoorContext{
		Location:  snap.Location.Label(),
		Condition: snap.Condition,
	}
	if snap.HasTemp {
		out.Temp = fmtNum(convTemp(snap.TempC)) + " " + tu
	}
	if snap.HasFeels {
		out.FeelsLike = fmtNum(convTemp(snap.FeelsLikeC)) + " " + tu
	}
	if snap.HasDewPoint {
		out.DewPoint = fmtNum(convTemp(snap.DewPointC)) + " " + tu
	}
	if snap.HasRH {
		out.Humidity = fmtNum(snap.RH) + "%"
	}
	if snap.HasWind {
		w := fmtNum(snap.WindKmh) + " km/h"
		if snap.HasGust && snap.GustKmh >= snap.WindKmh+10 {
			w += " (gusts " + fmtNum(snap.GustKmh) + " km/h)"
		}
		out.Wind = w
	}
	if snap.HasPrecip && snap.PrecipMM > 0 {
		out.Precipitation = fmtNum(snap.PrecipMM) + " mm"
	}
	if snap.HasPressure {
		out.Pressure = fmtNum(snap.PressureHPa) + " hPa"
	}
	if snap.HasPM25 {
		out.PM25 = fmtNum(snap.PM25) + " µg/m³"
	}
	if snap.HasPM10 {
		out.PM10 = fmtNum(snap.PM10) + " µg/m³"
	}
	if snap.HasUSAQI {
		out.USAQI = fmtNum(snap.USAQI)
		out.AQICategory = weather.USAQICategory(snap.USAQI)
	}
	if snap.HasOzone {
		out.Ozone = fmtNum(snap.Ozone) + " µg/m³"
	}
	if snap.HasNO2 {
		out.NO2 = fmtNum(snap.NO2) + " µg/m³"
	}

	todayLocal := now.In(loc).Format("2006-01-02")
	var (
		hasMinT, hasMinRH, hasMaxPM bool
		minT, maxT, minRH, maxRH    float64
		maxPM25                     float64
	)
	for _, hp := range snap.Hourly {
		if hp.TS.Before(from.Truncate(time.Hour)) || hp.TS.After(now.Add(time.Hour)) {
			continue
		}
		tsLocal := hp.TS.In(loc)
		when := tsLocal.Format("15:04")
		if tsLocal.Format("2006-01-02") != todayLocal {
			when = tsLocal.Format("Jan 2 15:04")
		}
		op := ai.OutdoorPoint{When: when}
		if hp.HasTemp {
			tv := round1(convTemp(hp.TempC))
			op.Temp = &tv
			if !hasMinT || tv < minT {
				minT = tv
			}
			if !hasMinT || tv > maxT {
				maxT = tv
			}
			hasMinT = true
		}
		if hp.HasRH {
			rv := round1(hp.RH)
			op.RH = &rv
			if !hasMinRH || rv < minRH {
				minRH = rv
			}
			if !hasMinRH || rv > maxRH {
				maxRH = rv
			}
			hasMinRH = true
		}
		if hp.HasPrecip && hp.PrecipMM > 0 {
			pv := round1(hp.PrecipMM)
			op.PrecipMM = &pv
		}
		if hp.HasPM25 {
			pm := round1(hp.PM25)
			op.PM25 = &pm
			if !hasMaxPM || pm > maxPM25 {
				maxPM25 = pm
			}
			hasMaxPM = true
		}
		if hp.HasUSAQI {
			aq := round1(hp.USAQI)
			op.USAQI = &aq
		}
		if hp.HasCode {
			op.Condition = weather.ConditionText(hp.WeatherCode)
		}
		out.Hourly = append(out.Hourly, op)
	}
	if hasMinT {
		out.DayTempRange = fmtNum(minT) + " to " + fmtNum(maxT) + " " + tu
	}
	if hasMinRH {
		out.DayRHRange = fmtNum(minRH) + " to " + fmtNum(maxRH) + "%"
	}
	if hasMaxPM {
		out.DayPM25Peak = fmtNum(maxPM25) + " µg/m³"
	}
	return out
}

func computeCorrelations(props map[string]store.PropSnap, standbyOff bool, indoorHourly map[string][]store.Point, out *weather.Snapshot, tempUnit string) []ai.Correlation {
	var corrs []ai.Correlation

	fmtTemp := func(c float64) string {
		if tempUnit == "F" {
			return fmtNum(c*9/5+32) + " °F"
		}
		return fmtNum(c) + " °C"
	}
	fmtDeltaTemp := func(dc float64) string {
		if tempUnit == "F" {
			return fmtNum(math.Abs(dc)*9/5) + " °F"
		}
		return fmtNum(math.Abs(dc)) + " °C"
	}

	hasInT := !standbyOff && propHas(props, "3.3")
	inT := propF(props, "3.3")
	hasInRH := !standbyOff && propHas(props, "3.2")
	inRH := propF(props, "3.2")
	hasInPM25 := !standbyOff && propHas(props, "3.5")
	inPM25 := propF(props, "3.5")

	// 1. Outdoor vs indoor climate & psychrometric moisture physics.
	if out != nil && hasInT && out.HasTemp {
		diff := inT - out.TempC
		outTd, hasOutTd := outdoorDewPointC(out)
		if hasInRH && inRH > 0 && hasOutTd {
			inTd := dewPointC(inT, inRH)
			eqRH := equilibriumRH(outTd, inT)
			switch {
			case diff >= 5 && inRH <= 42 && eqRH < inRH-5:
				corrs = append(corrs, ai.Correlation{
					Kind: "climate",
					Pair: "Indoor humidity vs outdoor cold air",
					Observation: fmt.Sprintf(
						"Room is %s warmer than outdoors (%s inside vs %s outside); outdoor air (dew point %s) drops to about %s%% RH when heated to room temperature, explaining the drier %s%% indoor humidity.",
						fmtDeltaTemp(diff), fmtTemp(inT), fmtTemp(out.TempC), fmtTemp(outTd), fmtNum(eqRH), fmtNum(inRH),
					),
				})
			case outTd >= 13 && inRH >= 55 && math.Abs(inTd-outTd) <= 4:
				corrs = append(corrs, ai.Correlation{
					Kind: "climate",
					Pair: "Indoor humidity vs humid outdoor air",
					Observation: fmt.Sprintf(
						"Humid outdoor air (dew point %s, %s%% RH outside) aligns closely with indoor moisture (dew point %s, %s%% RH inside).",
						fmtTemp(outTd), fmtNum(out.RH), fmtTemp(inTd), fmtNum(inRH),
					),
				})
			case math.Abs(diff) >= 4:
				dir := "warmer"
				if diff < 0 {
					dir = "cooler"
				}
				corrs = append(corrs, ai.Correlation{
					Kind: "climate",
					Pair: "Indoor vs outdoor temperature",
					Observation: fmt.Sprintf(
						"Indoors is %s %s than outdoors (%s inside vs %s outside; indoor dew point %s vs outdoor %s).",
						fmtDeltaTemp(diff), dir, fmtTemp(inT), fmtTemp(out.TempC), fmtTemp(inTd), fmtTemp(outTd),
					),
				})
			}
		} else if math.Abs(diff) >= 4 {
			dir := "warmer"
			if diff < 0 {
				dir = "cooler"
			}
			corrs = append(corrs, ai.Correlation{
				Kind: "climate",
				Pair: "Indoor vs outdoor temperature",
				Observation: fmt.Sprintf(
					"Indoors is %s %s than outdoors (%s inside vs %s outside).",
					fmtDeltaTemp(diff), dir, fmtTemp(inT), fmtTemp(out.TempC),
				),
			})
		}
	}

	// 2. Indoor vs outdoor particulate comparison (filtration vs indoor source).
	if out != nil && hasInPM25 && out.HasPM25 {
		switch {
		case out.PM25 >= 5 && inPM25 <= 0.5*out.PM25:
			pctLower := math.Round((1 - inPM25/out.PM25) * 100)
			corrs = append(corrs, ai.Correlation{
				Kind: "particles",
				Pair: "Indoor vs outdoor PM2.5",
				Observation: fmt.Sprintf(
					"Indoor PM2.5 (%s µg/m³) is %.0f%% lower than outdoor PM2.5 (%s µg/m³), showing effective indoor filtration against outside particulates.",
					fmtNum(inPM25), pctLower, fmtNum(out.PM25),
				),
			})
		case inPM25 >= 9.1 && out.PM25 < 9.1 && inPM25 >= out.PM25+5:
			corrs = append(corrs, ai.Correlation{
				Kind: "particles",
				Pair: "Indoor vs outdoor PM2.5",
				Observation: fmt.Sprintf(
					"Indoor PM2.5 (%s µg/m³) is elevated while outdoor PM2.5 is low (%s µg/m³), pointing to an indoor particle source rather than outdoor air.",
					fmtNum(inPM25), fmtNum(out.PM25),
				),
			})
		case inPM25 >= 9.1 && out.PM25 >= 9.1:
			corrs = append(corrs, ai.Correlation{
				Kind: "particles",
				Pair: "Indoor vs outdoor PM2.5",
				Observation: fmt.Sprintf(
					"Both indoor (%s µg/m³) and outdoor (%s µg/m³) PM2.5 are elevated, suggesting outdoor particulates may be entering indoors.",
					fmtNum(inPM25), fmtNum(out.PM25),
				),
			})
		}
	}

	// 3. Aligned hourly Pearson correlations (indoor vs outdoor and indoor cross-metric).
	if len(indoorHourly) > 0 {
		inMaps := map[string]map[int64]float64{}
		for id, pts := range indoorHourly {
			m := make(map[int64]float64, len(pts))
			scale := 1.0
			if id == "hcho" {
				scale = 0.001
			}
			for _, pt := range pts {
				m[pt.TS.UTC().Truncate(time.Hour).Unix()] = pt.V * scale
			}
			inMaps[id] = m
		}

		if out != nil && len(out.Hourly) > 0 {
			outT := map[int64]float64{}
			outRH := map[int64]float64{}
			outTd := map[int64]float64{}
			outPM25 := map[int64]float64{}
			outPM10 := map[int64]float64{}
			for _, hp := range out.Hourly {
				k := hp.TS.UTC().Truncate(time.Hour).Unix()
				if hp.HasTemp {
					outT[k] = hp.TempC
				}
				if hp.HasRH {
					outRH[k] = hp.RH
				}
				if hp.HasDewPoint {
					outTd[k] = hp.DewPointC
				} else if hp.HasTemp && hp.HasRH && hp.RH > 0 {
					outTd[k] = dewPointC(hp.TempC, hp.RH)
				}
				if hp.HasPM25 {
					outPM25[k] = hp.PM25
				}
				if hp.HasPM10 {
					outPM10[k] = hp.PM10
				}
			}

			addPair := func(pair string, a, b map[int64]float64, minA, minB float64, posText, negText string) {
				if r, n, ok := alignedPearson(a, b, minA, minB); ok && math.Abs(r) >= 0.55 {
					rr := math.Round(r*100) / 100
					obs := posText
					if r < 0 {
						obs = negText
					}
					corrs = append(corrs, ai.Correlation{
						Kind:        "hourly",
						Pair:        pair,
						Coefficient: &rr,
						Samples:     n,
						Observation: obs,
					})
				}
			}

			addPair("Indoor vs outdoor temperature", inMaps["t"], outT, 0.4, 1.0,
				"Indoor temperature tracked outdoor temperature upward and downward over today's hours.",
				"Indoor temperature moved opposite outdoor temperature across today's hours.")
			addPair("Indoor vs outdoor humidity", inMaps["rh"], outRH, 1.5, 3.0,
				"Indoor humidity rose and fell in step with outdoor relative humidity today.",
				"Indoor humidity moved opposite outdoor relative humidity today.")
			addPair("Indoor humidity vs outdoor dew point", inMaps["rh"], outTd, 1.5, 1.0,
				"Indoor humidity tracked outdoor moisture content (dew point) across today's hours.",
				"Indoor humidity moved opposite outdoor moisture content (dew point) today.")
			addPair("Indoor vs outdoor PM2.5", inMaps["pm25"], outPM25, 2.0, 2.0,
				"Indoor PM2.5 changes tracked outdoor PM2.5 levels across today's hours.",
				"Indoor PM2.5 moved independently of outdoor PM2.5 levels today.")
			addPair("Indoor vs outdoor PM10", inMaps["pm10"], outPM10, 3.0, 3.0,
				"Indoor PM10 tracked outdoor coarse particle levels across today's hours.",
				"Indoor PM10 moved opposite outdoor coarse particle levels today.")
		}

		// Indoor cross-metric hourly correlations.
		addIndoorPair := func(pair, idA, idB string, minA, minB float64, posText, negText string) {
			if r, n, ok := alignedPearson(inMaps[idA], inMaps[idB], minA, minB); ok && math.Abs(r) >= 0.60 {
				rr := math.Round(r*100) / 100
				obs := posText
				if r < 0 {
					obs = negText
				}
				corrs = append(corrs, ai.Correlation{
					Kind:        "indoor_pattern",
					Pair:        pair,
					Coefficient: &rr,
					Samples:     n,
					Observation: obs,
				})
			}
		}

		addIndoorPair("TVOC vs HCHO", "tvoc", "hcho", 20.0, 0.01,
			"TVOC and formaldehyde (HCHO) rose and fell together today, pointing to a shared indoor gas or vapor source.",
			"TVOC and formaldehyde moved in opposite directions today.")
		addIndoorPair("PM2.5 vs PM10", "pm25", "pm10", 2.0, 3.0,
			"Fine (PM2.5) and coarse (PM10) particles moved together today.",
			"Fine and coarse particles diverged today.")
		addIndoorPair("PM2.5 vs TVOC", "pm25", "tvoc", 2.0, 20.0,
			"Fine particles and TVOC climbed together today, consistent with cooking, smoke, or aerosols.",
			"Fine particles and TVOC moved in opposite directions today.")
		addIndoorPair("Indoor temperature vs humidity", "t", "rh", 0.4, 1.5,
			"Indoor temperature and relative humidity rose together today.",
			"Indoor relative humidity dipped as room temperature warmed today.")

		// Detect indoor gaseous spike (TVOC/HCHO) while indoor fine particles remained low.
		tvocPeak := maxPointValue(indoorHourly["tvoc"], 1.0)
		hchoPeak := maxPointValue(indoorHourly["hcho"], 0.001)
		pm25Peak := maxPointValue(indoorHourly["pm25"], 1.0)
		if (tvocPeak >= 200 || hchoPeak >= 0.08) && len(indoorHourly["pm25"]) > 0 && pm25Peak < 9.1 {
			corrs = append(corrs, ai.Correlation{
				Kind: "indoor_pattern",
				Pair: "Gases vs particles",
				Observation: fmt.Sprintf(
					"VOCs/formaldehyde peaked indoors (TVOC up to %s µg/m³, HCHO up to %s mg/m³) while indoor PM2.5 stayed low (peak %s µg/m³), indicating a gaseous indoor source (vapors, cleaning, or off-gassing) rather than dust, smoke, or outdoor haze.",
					fmtNum(tvocPeak), fmtNum(hchoPeak), fmtNum(pm25Peak),
				),
			})
		}
	}

	// 4. Outdoor ventilation suitability context.
	if out != nil && (out.HasPM25 || out.HasUSAQI) {
		switch {
		case (out.HasUSAQI && out.USAQI > 100) || (out.HasPM25 && out.PM25 >= 25):
			corrs = append(corrs, ai.Correlation{
				Kind: "ventilation",
				Pair: "Outdoor air quality",
				Observation: fmt.Sprintf(
					"Outdoor air quality is degraded (%s, PM2.5 %s µg/m³); keeping windows closed avoids pulling outside particles indoors.",
					weather.USAQICategory(out.USAQI), fmtNum(out.PM25),
				),
			})
		case out.HasPM25 && out.PM25 < 9.1 && (!out.HasUSAQI || out.USAQI <= 50):
			obs := fmt.Sprintf("Outdoor particulate levels are clean (PM2.5 %s µg/m³)", fmtNum(out.PM25))
			if out.HasTemp {
				obs += " at " + fmtTemp(out.TempC)
			}
			obs += ", suitable for brief ventilation if indoor VOCs rise."
			corrs = append(corrs, ai.Correlation{
				Kind:        "ventilation",
				Pair:        "Outdoor air quality",
				Observation: obs,
			})
		}
	}

	return corrs
}

func outdoorDewPointC(out *weather.Snapshot) (float64, bool) {
	if out == nil {
		return 0, false
	}
	if out.HasDewPoint {
		return out.DewPointC, true
	}
	if out.HasTemp && out.HasRH && out.RH > 0 {
		return dewPointC(out.TempC, out.RH), true
	}
	return 0, false
}

// dewPointC computes dew point in °C using the Magnus-Tetens approximation.
func dewPointC(tempC, rh float64) float64 {
	if rh < 1 {
		rh = 1
	}
	if rh > 100 {
		rh = 100
	}
	const a, b = 17.625, 243.04
	gamma := math.Log(rh/100.0) + (a*tempC)/(b+tempC)
	return (b * gamma) / (a - gamma)
}

// equilibriumRH returns the relative humidity (%) of air with dewPointC warmed or cooled to targetTempC.
func equilibriumRH(dewPtC, targetTempC float64) float64 {
	const a, b = 17.625, 243.04
	rh := 100.0 * math.Exp((a*dewPtC)/(b+dewPtC)-(a*targetTempC)/(b+targetTempC))
	if rh < 0 {
		return 0
	}
	if rh > 100 {
		return 100
	}
	return rh
}

func alignedPearson(a, b map[int64]float64, minStdA, minStdB float64) (float64, int, bool) {
	if len(a) < 4 || len(b) < 4 {
		return 0, 0, false
	}
	var xs, ys []float64
	for k, vx := range a {
		if vy, ok := b[k]; ok {
			xs = append(xs, vx)
			ys = append(ys, vy)
		}
	}
	n := len(xs)
	if n < 4 {
		return 0, n, false
	}
	var sumX, sumY float64
	for i := range xs {
		sumX += xs[i]
		sumY += ys[i]
	}
	meanX := sumX / float64(n)
	meanY := sumY / float64(n)
	var cov, varX, varY float64
	for i := range xs {
		dx := xs[i] - meanX
		dy := ys[i] - meanY
		cov += dx * dy
		varX += dx * dx
		varY += dy * dy
	}
	stdX := math.Sqrt(varX / float64(n))
	stdY := math.Sqrt(varY / float64(n))
	if stdX < minStdA || stdY < minStdB || varX == 0 || varY == 0 {
		return 0, n, false
	}
	return cov / math.Sqrt(varX*varY), n, true
}

func maxPointValue(pts []store.Point, scale float64) float64 {
	best := 0.0
	for i, pt := range pts {
		v := pt.V
		if pt.Range && pt.Max > v {
			v = pt.Max
		}
		v *= scale
		if i == 0 || v > best {
			best = v
		}
	}
	return best
}
