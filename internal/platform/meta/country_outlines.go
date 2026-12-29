// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	_ "embed"
	"math"
	"slices"
	"strings"
	"sync"
)

// countryOutlinesText holds the outline of every country, one ring per line: the ISO code, a space and
// an encoded polyline, after a header of lines that start with # (country_outlines_gen.go, which writes it from Natural Earth's public domain
// 1:10m polygons). A vertex is within about 3 km of the source line. Overseas parts the source draws as
// their state's carry the state's code: Réunion is FR. Crimea is RU, and Donetsk and Luhansk, sanctioned
// on their own, are "??" as well as UA.
//
//go:embed country_outlines.txt
var countryOutlinesText string

// outlineOf names the country whose outline holds a territory that has an ISO code of its own and no
// outline.
var outlineOf = map[string]string{
	"GF": "FR", "GP": "FR", "MQ": "FR", "RE": "FR", "YT": "FR", "BQ": "NL",
	"BV": "NO", "SJ": "NO", "CC": "AU", "CX": "AU", "TK": "NZ",
}

const (
	earthRadiusKm = 6371
	// outlineMarginKm is added to every distance: more than the outlines and the flat-map arithmetic
	// are off, so a country just outside the stated distance counts as reached.
	outlineMarginKm = 5
)

// countryRing is one closed line of a country's outline: an outer edge, or a hole in one.
type countryRing struct {
	country  string
	vertices [][2]float64 // longitude, latitude
}

var countryRings = sync.OnceValue(func() []countryRing {
	var out []countryRing
	for line := range strings.Lines(countryOutlinesText) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		code, encoded, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		out = append(out, countryRing{code, decodeOutline(encoded)})
	}
	return out
})

// decodeOutline reads an encoded polyline of hundredths of a degree, longitude first.
func decodeOutline(s string) [][2]float64 {
	var out [][2]float64
	var at [2]int
	axis, value, shift := 0, 0, 0
	for i := range len(s) {
		b := int(s[i]) - 63
		value |= (b & 0x1f) << shift
		if shift += 5; b >= 0x20 {
			continue
		}
		delta := value >> 1
		if value&1 != 0 {
			delta = ^delta
		}
		at[axis] += delta
		if axis == 1 {
			out = append(out, [2]float64{float64(at[0]) / 100, float64(at[1]) / 100})
		}
		axis, value, shift = 1-axis, 0, 0
	}
	return out
}

// countriesWithin returns, sorted, the code of every country any part of which lies within km (plus
// outlineMarginKm) of a point. "??" stands for a sanctioned province or a disputed area
// without a code.
func countriesWithin(lat, lon, km float64) []string {
	inside := map[string]bool{}
	near := map[string]bool{}
	for _, ring := range countryRings() {
		crossed, distance := ring.locate(lat, lon)
		if crossed {
			inside[ring.country] = !inside[ring.country] // an even count is outside, or in a hole
		}
		if distance <= km+outlineMarginKm {
			near[ring.country] = true
		}
	}
	var out []string
	for country, in := range inside {
		if in {
			near[country] = true
		}
	}
	for country := range near {
		out = append(out, country)
	}
	slices.Sort(out)
	return out
}

// locate reports whether a line north from the point crosses the ring an odd number of times, and the
// distance in kilometers from the point to the ring's nearest edge. The nearest place is found on a
// map flat around the point, on which the outline's straight lines stay straight, and then measured on
// the sphere.
func (r countryRing) locate(lat, lon float64) (crossed bool, distance float64) {
	shrink := math.Cos(radians(lat))
	nearest, east, north := math.Inf(1), 0.0, 0.0
	prev := r.vertices[len(r.vertices)-1]
	px, py := degreesEast(lon, prev[0]), prev[1]-lat
	for _, v := range r.vertices {
		if (v[0] > lon) != (prev[0] > lon) && lat < prev[1]+(lon-prev[0])*(v[1]-prev[1])/(v[0]-prev[0]) {
			crossed = !crossed
		}
		x, y := degreesEast(lon, v[0]), v[1]-lat
		if math.Abs(x-px) <= 180 { // else the edge is on the far side of the world
			ex, ey := nearestOnSegment(px*shrink, py, x*shrink, y)
			if d := math.Hypot(ex, ey); d < nearest {
				nearest, east, north = d, ex/shrink, ey
			}
		}
		prev, px, py = v, x, y
	}
	return crossed, sphereKm(lat, lat+north, east)
}

// degreesEast is how far east of from the longitude to lies, the short way round: -180 to 180.
func degreesEast(from, to float64) float64 {
	return math.Mod(to-from+540, 360) - 180
}

// nearestOnSegment is the point of the segment between two points that is nearest to the origin.
func nearestOnSegment(x1, y1, x2, y2 float64) (x, y float64) {
	dx, dy := x2-x1, y2-y1
	t := 0.0
	if l := dx*dx + dy*dy; l > 0 {
		t = min(1, max(0, -(x1*dx+y1*dy)/l))
	}
	return x1 + t*dx, y1 + t*dy
}

// sphereKm is the great-circle distance between two latitudes a number of degrees of longitude apart.
func sphereKm(lat1, lat2, east float64) float64 {
	h := math.Pow(math.Sin(radians(lat2-lat1)/2), 2) +
		math.Cos(radians(lat1))*math.Cos(radians(lat2))*math.Pow(math.Sin(radians(east)/2), 2)
	return 2 * earthRadiusKm * math.Asin(math.Sqrt(min(1, h)))
}

func radians(degrees float64) float64 { return degrees * math.Pi / 180 }
