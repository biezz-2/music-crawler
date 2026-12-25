package main

import "testing"

func TestParseFlacSpec(t *testing.T) {
	cases := []struct {
		signals []string
		bit     int
		rate    int
		label   string
	}{
		{[]string{"24bit Flac", "track.flac", "gd1992.flac2496"}, 24, 96000, "FLAC 24-bit/96 kHz"},
		{[]string{"Flac", "track.flac", "gd1977.flac16"}, 16, 0, "FLAC 16-bit"},
		{[]string{"24bit Flac", "A Faded Summer Love.flac", "78_x_gbia1"}, 24, 0, "FLAC 24-bit"},
		{[]string{"song 24-bit/192kHz.flac"}, 24, 192000, "FLAC 24-bit/192 kHz"},
		{[]string{"song 16/44.1.flac"}, 16, 44100, "FLAC 16-bit/44.1 kHz"},
		{[]string{"song.flac1644"}, 16, 44100, "FLAC 16-bit/44.1 kHz"},
		{[]string{"song 96kHz.flac"}, 0, 96000, "FLAC 96 kHz"},
		{[]string{"song.flac"}, 0, 0, "FLAC"},
		// Format file menang atas identifier yang bertentangan.
		{[]string{"24bit Flac", "x.flac", "item.flac16"}, 24, 0, "FLAC 24-bit"},
	}
	for _, c := range cases {
		sp := parseFlacSpec(c.signals...)
		if sp.BitDepth != c.bit || sp.SampleRateHz != c.rate || sp.Label != c.label {
			t.Errorf("%v -> %+v, mau bit=%d rate=%d label=%q", c.signals, sp, c.bit, c.rate, c.label)
		}
	}
	// Urutan skor: 24/192 > 24/96 > 24/48 > 24/? (efektif 48k) >
	// 24/44.1 > 16/96 > 16/? = tak dikenal (efektif 16/44.1).
	order := []flacSpec{
		parseFlacSpec("24bit Flac", "x.flac24192"),
		parseFlacSpec("x.flac2496"),
		parseFlacSpec("24/48"),
		parseFlacSpec("24bit Flac"),
		parseFlacSpec("24/44.1"),
		parseFlacSpec("16/96"),
		parseFlacSpec("x.flac16"),
	}
	for i := 1; i < len(order); i++ {
		if order[i-1].Score <= order[i].Score {
			t.Errorf("skor tidak menurun di %d: %+v <= %+v", i, order[i-1], order[i])
		}
	}
}

func TestExtractSpecAny(t *testing.T) {
	meta := []any{map[string]any{"name": "streams", "value": []any{
		map[string]any{"name": "header", "value": []any{
			map[string]any{"name": "audio_sample_rate", "value": float64(96000)},
			map[string]any{"name": "bits_per_sample", "value": float64(24)},
		}},
	}}}
	sp := extractSpecAny(meta)
	if sp.BitDepth != 24 || sp.SampleRateHz != 96000 {
		t.Fatalf("extractSpecAny -> %+v", sp)
	}
}

func mkTrack(title string, rel float64, spec string) Track {
	tr := Track{"title": title, "relevanceScore": rel}
	applyFlacSpec(tr, parseFlacSpec(spec), 0)
	return tr
}

func TestSortFlacTracks(t *testing.T) {
	tracks := []Track{
		mkTrack("exact-16", 11.4, "x.flac16"),
		mkTrack("exact-24-96", 10.2, "x.flac2496"),
		mkTrack("exact-24-192", 9.0, "24/192"),
		mkTrack("tangential-24-192", 1.0, "24/192"),
		mkTrack("exact-unknown", 11.0, "x.flac"),
	}
	sortFlacTracks(tracks)
	want := []string{"exact-24-192", "exact-24-96", "exact-16", "exact-unknown", "tangential-24-192"}
	// exact-16 (16-bit eksplisit, skor = tak dikenal) menang relevansi.
	for i, w := range want {
		if tracks[i]["title"] != w {
			t.Fatalf("urutan[%d]=%v mau %v (semua: %v)", i, tracks[i]["title"], w, tracks)
		}
	}
}
