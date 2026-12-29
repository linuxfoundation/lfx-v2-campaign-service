// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

//go:build ignore

// This program writes country_outlines.txt from Natural Earth's 1:10m country polygons (public
// domain). Run it with `go run country_outlines_gen.go <ne_10m_admin_0_countries.geojson>`; the
// input is geojson/ne_10m_admin_0_countries.geojson of github.com/nvkelso/natural-earth-vector at
// tag v5.1.2.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strings"
)

// tolerance is, in degrees, how far a dropped vertex may lie from the simplified line.
const tolerance = 0.02

// noCode names the country of the areas Natural Earth gives no ISO code. The others are disputed, and
// are written as "??", which the reader treats as a place no campaign may target.
var noCode = map[string]string{
	"Dhekelia Sovereign Base Area": "CY", "Akrotiri Sovereign Base Area": "CY",
	"Northern Cyprus": "CY", "Cyprus No Mans Area": "CY",
	"Somaliland": "SO", "US Naval Base Guantanamo Bay": "CU",
}

type point [2]float64

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: go run country_outlines_gen.go <ne_10m_admin_0_countries.geojson>")
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	var doc struct {
		Features []struct {
			Properties struct {
				Admin string `json:"ADMIN"`
				Code  string `json:"ISO_A2_EH"`
			} `json:"properties"`
			Geometry struct {
				Type        string          `json:"type"`
				Coordinates json.RawMessage `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		log.Fatal(err)
	}
	var lines []string
	for _, f := range doc.Features {
		code := f.Properties.Code
		if len(code) != 2 {
			if code = noCode[f.Properties.Admin]; code == "" {
				code = "??"
			}
		}
		var polygons [][][]point
		if f.Geometry.Type == "Polygon" {
			polygons = make([][][]point, 1)
			err = json.Unmarshal(f.Geometry.Coordinates, &polygons[0])
		} else {
			err = json.Unmarshal(f.Geometry.Coordinates, &polygons)
		}
		if err != nil {
			log.Fatalf("%s: %v", f.Properties.Admin, err)
		}
		for _, rings := range polygons {
			for _, ring := range rings {
				lines = append(lines, code+" "+encode(simplify(ring)))
			}
		}
	}
	sort.Strings(lines)
	if err := os.WriteFile("country_outlines.txt", []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(lines), "rings")
}

// simplify is Douglas-Peucker: it keeps the vertices that lie further than tolerance from the line
// between their kept neighbours.
func simplify(p []point) []point {
	keep := make([]bool, len(p))
	keep[0], keep[len(p)-1] = true, true
	for stack := [][2]int{{0, len(p) - 1}}; len(stack) > 0; {
		a, b := stack[len(stack)-1][0], stack[len(stack)-1][1]
		stack = stack[:len(stack)-1]
		dx, dy := p[b][0]-p[a][0], p[b][1]-p[a][1]
		worst, at := tolerance, -1
		for i := a + 1; i < b; i++ {
			x, y, t := p[i][0]-p[a][0], p[i][1]-p[a][1], 0.0
			if l := dx*dx + dy*dy; l > 0 {
				t = min(1, max(0, (x*dx+y*dy)/l))
			}
			if d := math.Hypot(x-t*dx, y-t*dy); d > worst {
				worst, at = d, i
			}
		}
		if at > 0 {
			keep[at] = true
			stack = append(stack, [2]int{a, at}, [2]int{at, b})
		}
	}
	var out []point
	for i, k := range keep {
		if k {
			out = append(out, p[i])
		}
	}
	return out
}

// encode writes a ring as an encoded polyline: hundredths of a degree, longitude first, each vertex
// as its difference from the last.
func encode(ring []point) string {
	var sb strings.Builder
	var last [2]int
	for i, p := range ring {
		at := [2]int{int(math.Round(p[0] * 100)), int(math.Round(p[1] * 100))}
		if i > 0 && at == last {
			continue
		}
		for j := range at {
			v := (at[j] - last[j]) << 1
			if v < 0 {
				v = ^v
			}
			for ; v >= 0x20; v >>= 5 {
				sb.WriteByte(byte(0x20|v&0x1f) + 63)
			}
			sb.WriteByte(byte(v) + 63)
		}
		last = at
	}
	return sb.String()
}
