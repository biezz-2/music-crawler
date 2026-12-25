package main

// Resolusi FLAC: parse bit depth/sample rate dari sinyal eksplisit saja
// (format IA "24bit Flac", nama file, identifier "flac2496", metadata
// Wikimedia, field numerik Subsonic). Field bitDepth/sampleRateHz hanya
// diisi bila benar-benar diketahui; skor ranking memakai nilai efektif
// (tak dikenal dianggap 16-bit/44,1 kHz, 24-bit tanpa rate dianggap
// 48 kHz) agar FLAC hi-res tidak tenggelam di bawah 16-bit.

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type flacSpec struct {
	BitDepth     int
	SampleRateHz int
	Score        int
	Label        string
}

var (
	// flac24, flac2496, flac1644, flac16, flac-24-96 (rate sesudahnya
	// ditangkap pola lain bila terpisah tanda hubung)
	flacCompactRe = regexp.MustCompile(`flac[\s._-]?(16|24|32)(44|48|88|96|176|192)?\b`)
	bitDepthRe    = regexp.MustCompile(`\b(16|24|32)[\s-]?(?:bit|bits)\b`)
	// 24/96, 24-96, 16/44.1, 24/192kHz
	slashSpecRe = regexp.MustCompile(`\b(16|24|32)\s*[/-]\s*(44\.1|48|88\.2|96|176\.4|192|384)(?:\s*k(?:hz)?)?\b`)
	khzRe       = regexp.MustCompile(`\b(44\.1|48|88\.2|96|176\.4|192|384)\s*k(?:hz)?\b`)
	hzRe        = regexp.MustCompile(`\b(44100|48000|88200|96000|176400|192000|384000)\s*hz\b`)
)

var khzToHz = map[string]int{
	"44": 44100, "44.1": 44100, "48": 48000, "88": 88200, "88.2": 88200,
	"96": 96000, "176": 176400, "176.4": 176400, "192": 192000, "384": 384000,
}

func (sp *flacSpec) fill(bit, rate int) {
	if sp.BitDepth == 0 && bit > 0 {
		sp.BitDepth = bit
	}
	if sp.SampleRateHz == 0 && rate > 0 {
		sp.SampleRateHz = rate
	}
}

// parseFlacSpec membaca sinyal berurutan prioritas (format file, nama
// file, identifier): nilai pertama yang ditemukan menang, sinyal
// berikutnya hanya mengisi yang masih kosong.
func parseFlacSpec(signals ...string) flacSpec {
	var sp flacSpec
	for _, sig := range signals {
		low := strings.ToLower(sig)
		if low == "" {
			continue
		}
		if m := slashSpecRe.FindStringSubmatch(low); m != nil {
			bit, _ := strconv.Atoi(m[1])
			sp.fill(bit, khzToHz[m[2]])
		}
		if m := flacCompactRe.FindStringSubmatch(low); m != nil {
			bit, _ := strconv.Atoi(m[1])
			sp.fill(bit, khzToHz[m[2]])
		}
		if m := bitDepthRe.FindStringSubmatch(low); m != nil {
			bit, _ := strconv.Atoi(m[1])
			sp.fill(bit, 0)
		}
		if m := khzRe.FindStringSubmatch(low); m != nil {
			sp.fill(0, khzToHz[m[1]])
		}
		if m := hzRe.FindStringSubmatch(low); m != nil {
			rate, _ := strconv.Atoi(m[1])
			sp.fill(0, rate)
		}
		if sp.BitDepth > 0 && sp.SampleRateHz > 0 {
			break
		}
	}
	sp.finish()
	return sp
}

func (sp *flacSpec) finish() {
	effBit := sp.BitDepth
	if effBit == 0 {
		effBit = 16
	}
	effRate := sp.SampleRateHz
	if effRate == 0 {
		if sp.BitDepth >= 24 {
			effRate = 48000
		} else {
			effRate = 44100
		}
	}
	sp.Score = effBit*1000000 + effRate
	// Eksplisit menang atas tak-dikenal pada skor efektif yang sama.
	if sp.BitDepth > 0 {
		sp.Score += 2
	}
	if sp.SampleRateHz > 0 {
		sp.Score++
	}
	sp.Label = flacLabel(sp.BitDepth, sp.SampleRateHz)
}

func flacLabel(bit, rate int) string {
	khz := ""
	switch rate {
	case 44100:
		khz = "44.1 kHz"
	case 88200:
		khz = "88.2 kHz"
	case 176400:
		khz = "176.4 kHz"
	default:
		if rate > 0 {
			khz = strconv.Itoa(rate/1000) + " kHz"
		}
	}
	switch {
	case bit > 0 && khz != "":
		return "FLAC " + strconv.Itoa(bit) + "-bit/" + khz
	case bit > 0:
		return "FLAC " + strconv.Itoa(bit) + "-bit"
	case khz != "":
		return "FLAC " + khz
	default:
		return "FLAC"
	}
}

// specFromNumbers untuk provider berfield numerik (Subsonic/Wikimedia).
func specFromNumbers(bit, rate int) flacSpec {
	sp := flacSpec{}
	if bit == 16 || bit == 24 || bit == 32 {
		sp.BitDepth = bit
	}
	if rate >= 8000 && rate <= 768000 {
		sp.SampleRateHz = rate
	}
	sp.finish()
	return sp
}

// extractSpecAny menelusuri metadata bersarang (Wikimedia streams/header)
// mencari bits_per_sample/sample_rate. Dibatasi jumlah node agar hemat.
func extractSpecAny(v any) flacSpec {
	var sp flacSpec
	visits := 0
	var walk func(any)
	walk = func(x any) {
		if visits > 600 || (sp.BitDepth > 0 && sp.SampleRateHz > 0) {
			return
		}
		visits++
		switch n := x.(type) {
		case map[string]any:
			// Bentuk MediaWiki: {"name": "audio_sample_rate", "value": 96000}
			if name, ok := n["name"].(string); ok {
				applySpecKey(&sp, name, n["value"])
			}
			for k, val := range n {
				applySpecKey(&sp, k, val)
				walk(val)
			}
		case []any:
			for _, e := range n {
				walk(e)
			}
		}
	}
	walk(v)
	sp.finish()
	return sp
}

func applySpecKey(sp *flacSpec, key string, val any) {
	k := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(key))
	num, ok := metaNum(val)
	if !ok {
		if str, isStr := val.(string); isStr {
			if f, err := strconv.ParseFloat(strings.TrimSpace(str), 64); err == nil {
				num, ok = f, true
			}
		}
	}
	if !ok {
		return
	}
	switch k {
	case "bitspersample", "bitdepth", "bits":
		if b := int(num); b == 16 || b == 24 || b == 32 {
			sp.fill(b, 0)
		}
	case "samplerate", "audiosamplerate", "samplingrate":
		if r := int(num); r >= 8000 && r <= 768000 {
			sp.fill(0, r)
		}
	}
}

// mergeSpec: nilai a menang, b mengisi kekosongan.
func mergeSpec(a, b flacSpec) flacSpec {
	a.fill(b.BitDepth, b.SampleRateHz)
	a.finish()
	return a
}

func applyFlacSpec(t Track, sp flacSpec, bitrateKbps int) {
	t["audioQuality"] = sp.Label
	t["qualityScore"] = sp.Score
	if sp.BitDepth > 0 {
		t["bitDepth"] = sp.BitDepth
	}
	if sp.SampleRateHz > 0 {
		t["sampleRate"] = sp.SampleRateHz
		t["sampleRateHz"] = sp.SampleRateHz
	}
	if bitrateKbps > 0 {
		t["bitrateKbps"] = bitrateKbps
	}
}

func trackQualityScore(t Track) int {
	if v, ok := metaNum(t["qualityScore"]); ok && v > 0 {
		return int(v)
	}
	// Track lama/provider lain: parse dari label/id/judul.
	return parseFlacSpec(s(t["audioQuality"]), s(t["id"]), s(t["title"])).Score
}

func trackRelevance(t Track) float64 {
	v, _ := metaNum(t["relevanceScore"])
	return v
}

// sortFlacTracks: relevansi adalah gerbang ambang, sesudah itu kualitas
// resolusi tertinggi yang utama. Track relevan = relevanceScore >=
// min(4, setengah skor maksimum): match artis/judul persis lolos,
// hasil tangensial hi-res tidak menyalip match persis 16-bit.
// Di dalam gerbang: qualityScore desc, relevance desc, lalu urutan
// asal (track album tidak teracak oleh bitrate).
// Di bawah gerbang: relevance desc, lalu kualitas.
func sortFlacTracks(tracks []Track) {
	maxRel := 0.0
	for _, t := range tracks {
		if r := trackRelevance(t); r > maxRel {
			maxRel = r
		}
	}
	threshold := maxRel * 0.5
	if threshold > 4 {
		threshold = 4
	}
	sort.SliceStable(tracks, func(i, j int) bool {
		ri, rj := trackRelevance(tracks[i]), trackRelevance(tracks[j])
		ti, tj := ri >= threshold, rj >= threshold
		if ti != tj {
			return ti
		}
		qi, qj := trackQualityScore(tracks[i]), trackQualityScore(tracks[j])
		if ti {
			if qi != qj {
				return qi > qj
			}
			return ri > rj
		}
		if ri != rj {
			return ri > rj
		}
		return qi > qj
	})
}
