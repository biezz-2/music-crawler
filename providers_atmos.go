// Provider audio imersif untuk jalur /atmos.
//
// Kejujuran format adalah inti file ini:
//   - Dolby Atmos hanya untuk file demo resmi Dolby (E-AC-3 JOC di MP4);
//     butuh decoder Atmos, Stash tidak bisa memutarnya sebagai Atmos.
//   - Ambisonics/binaural TIDAK dilabeli Atmos. Ambisonics butuh decoder
//     ambisonics (render binaural/speaker); binaural adalah stereo headphone.
//   - "Atmos Max" bukan format audio; tidak dipakai sebagai label di sini.
//   - Katalog komersial (IAA, 2L, Apple, Tidal, Amazon, DTS:X, 360 Reality
//     Audio, Auro-3D) hanya link-out ke katalog resmi, tidak di-crawl isinya.
package main

import (
	"encoding/json"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// atmosTrack menyusun Track dengan field imersif yang eksplisit.
func atmosTrack(id, title, artist, album, stream, format, quality string,
	immersive, layout, codec, decoder string, playable, linkOut bool,
	license, licenseURL, source, provider string, score float64) Track {
	return Track{
		"id": id, "title": title, "artist": artist, "album": album,
		"streamURL": stream, "format": format, "audioQuality": quality,
		"immersiveFormat": immersive, "layout": layout, "codec": codec,
		"decoderRequired": decoder, "playableInStash": playable,
		"linkOut": linkOut, "downloadable": false,
		"license": license, "licenseURL": licenseURL, "sourceURL": source,
		"provider": provider, "relevanceScore": score,
	}
}

func qMatch(q, hay string) bool {
	if strings.TrimSpace(q) == "" {
		return true
	}
	low := strings.ToLower(hay)
	for _, w := range strings.Fields(strings.ToLower(q)) {
		if strings.Contains(low, w) {
			return true
		}
	}
	return false
}

// --- Demo resmi Dolby (terpublikasi di download.dolby.com) -----------------
var dolbyDemos = []struct {
	id, title, layout, file string
}{
	{"dolby:test-tones-7-1-4", "Dolby Atmos Test Tones 7.1.4 (channel check resmi)", "7.1.4",
		"https://download.dolby.com/us/en/test-tones/dolby-test-tones_7_1_4.mp4"},
	{"dolby:test-tones-9-1-6", "Dolby Atmos Test Tones 9.1.6 (resmi)", "9.1.6",
		"https://download.dolby.com/us/en/test-tones/dolby-test-tones_9_1_6.mp4"},
	{"dolby:trailer-amaze", "Dolby Atmos Trailer — Amaze (resmi)", "object-based",
		"https://download.dolby.com/us/en/test-tones/dolby-atmos-trailer_amaze_1080.mp4"},
	{"dolby:trailer-leaf", "Dolby Atmos Trailer — Leaf (resmi)", "object-based",
		"https://download.dolby.com/us/en/test-tones/dolby-atmos-trailer_leaf_1080.mp4"},
}

func searchDolbyDemos(q string) []Track {
	var out []Track
	for _, d := range dolbyDemos {
		if !qMatch(q, d.title+" dolby atmos demo test tones trailer "+d.layout) {
			continue
		}
		out = append(out, atmosTrack(d.id, d.title, "Dolby Laboratories", "Dolby Atmos demo resmi",
			d.file, "mp4", "Dolby Digital Plus (E-AC-3 JOC) + Atmos, lossy",
			"Dolby Atmos", d.layout, "E-AC-3 JOC (Dolby Digital Plus)",
			"decoder Dolby Atmos (AVR/soundbar/PC Atmos); tanpa decoder hanya core 5.1",
			false, false,
			"Demo resmi Dolby, hak cipta Dolby Laboratories; unduh dari server Dolby",
			"", "https://www.dolby.com/technologies/dolby-atmos/", "dolby-demo", 3))
	}
	return out
}

// --- Freesound ambisonics CC (token dari env, preview saja) ----------------
// Original ambisonics butuh OAuth2 untuk download; API token hanya memberi
// preview MP3/OGG. Preview dilabeli apa adanya, bukan file ambisonics asli.
func searchFreesoundAmbisonics(q string, limit int) []Track {
	token := os.Getenv("FREESOUND_TOKEN")
	if token == "" {
		return nil
	}
	limit = clampLimit(limit, 5, 20)
	query := strings.TrimSpace(q + " ambisonics")
	p := url.Values{
		"query":     {query},
		"fields":    {"id,name,username,license,previews,duration,tags,type,channels,samplerate,bitdepth,url"},
		"page_size": {"20"},
		"sort":      {"downloads_desc"},
	}
	body, err := getBytes("https://freesound.org/apiv2/search/text/?"+p.Encode(), time.Hour,
		map[string]string{"Authorization": "Token " + token, "Accept": "application/json"})
	if err != nil {
		return nil
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil
	}
	var out []Track
	for _, rv := range arr(obj(data)["results"]) {
		r := obj(rv)
		lic := s(r["license"])
		low := strings.ToLower(lic)
		if !strings.Contains(low, "creative commons") && !strings.Contains(low, "publicdomain") &&
			!strings.Contains(low, "cc0") {
			continue // fail-closed: hanya CC/PD
		}
		tags := strings.ToLower(s(r["tags"]))
		if !strings.Contains(tags, "ambisonic") && !strings.Contains(strings.ToLower(s(r["name"])), "ambisonic") {
			continue
		}
		prev := obj(r["previews"])
		stream := s(prev["preview-hq-mp3"])
		format := "mp3"
		if stream == "" {
			stream, format = s(prev["preview-hq-ogg"]), "ogg"
		}
		if stream == "" {
			continue
		}
		layout := "ambisonics (orde tak dinyatakan)"
		switch {
		case strings.Contains(tags, "hoa") || strings.Contains(tags, "third-order") || strings.Contains(tags, "3rd-order"):
			layout = "HOA (higher-order ambisonics)"
		case strings.Contains(tags, "foa") || strings.Contains(tags, "first-order") || strings.Contains(tags, "b-format"):
			layout = "FOA B-format (4 kanal)"
		}
		if ch := s(r["channels"]); ch != "" {
			layout += ", " + ch + " kanal original"
		}
		out = append(out, atmosTrack("freesound:"+s(r["id"]), s(r["name"]), s(r["username"]),
			"Freesound ambisonics", stream, format,
			"Preview "+strings.ToUpper(format)+" (lossy) — bukan file ambisonics original",
			"Ambisonics (bukan Dolby Atmos)", layout,
			"original "+s(r["type"])+"; preview "+format,
			"decoder ambisonics untuk original (download OAuth2 di Freesound); preview stereo bisa diputar apa adanya",
			true, false, lic, lic, s(r["url"]), "freesound", 2))
		if len(out) >= limit {
			break
		}
	}
	return out
}

// --- Internet Archive binaural/ambisonics, lisensi CC saja -----------------
func searchIAImmersive(q string, limit int) []Track {
	limit = clampLimit(limit, 5, 20)
	terms := "(subject:(ambisonics) OR subject:(binaural) OR title:(ambisonics) OR title:(binaural))"
	query := "(mediatype:audio OR mediatype:etree) AND licenseurl:(*creativecommons*) AND " + terms
	for _, w := range strings.Fields(q) {
		if t := strings.TrimSpace(termRe.ReplaceAllString(w, " ")); t != "" &&
			!strings.EqualFold(t, "ambisonics") && !strings.EqualFold(t, "binaural") &&
			!strings.EqualFold(t, "atmos") && !strings.EqualFold(t, "dolby") {
			query += " AND (title:(" + t + ") OR creator:(" + t + "))"
		}
	}
	p := url.Values{"q": {query}, "rows": {"12"}, "sort[]": {"downloads desc"}, "output": {"json"}}
	for _, f := range []string{"identifier", "title", "creator", "collection", "licenseurl", "downloads", "subject"} {
		p.Add("fl[]", f)
	}
	data, err := getJSON("https://archive.org/advancedsearch.php?"+p.Encode(), time.Hour)
	if err != nil {
		return nil
	}
	docs := arr(obj(obj(data)["response"])["docs"])
	metas := make([]any, len(docs))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, dv := range docs {
		wg.Add(1)
		go func(i int, ident string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			metas[i], _ = getJSON("https://archive.org/metadata/"+url.PathEscape(ident), 24*time.Hour)
		}(i, s(obj(dv)["identifier"]))
	}
	wg.Wait()
	var out []Track
	for di, dv := range docs {
		doc := obj(dv)
		lic := s(doc["licenseurl"])
		lowLic := strings.ToLower(lic)
		if !strings.Contains(lowLic, "creativecommons.org") && !strings.Contains(lowLic, "publicdomain") {
			continue // fail-closed: tanpa licenseurl CC/PD tidak disajikan
		}
		ident := s(doc["identifier"])
		meta := metas[di]
		if meta == nil {
			continue
		}
		md := obj(obj(meta)["metadata"])
		if lic == "" {
			lic = s(md["licenseurl"])
		}
		hay := strings.ToLower(s(doc["title"]) + " " + s(doc["subject"]) + " " + s(md["subject"]) + " " + s(md["title"]))
		immersive, layout, decoder := "Binaural (stereo headphone, bukan Dolby Atmos)", "2.0 binaural",
			"tidak ada; dengarkan dengan headphone"
		if strings.Contains(hay, "ambisonic") {
			immersive, layout = "Ambisonics (bukan Dolby Atmos)", "ambisonics (orde tak dinyatakan)"
			decoder = "decoder ambisonics untuk render speaker/binaural yang benar"
		}
		n := 0
		for _, fv := range arr(obj(meta)["files"]) {
			f := obj(fv)
			name := s(f["name"])
			low := strings.ToLower(name)
			format := ""
			for _, ext := range []string{"wav", "flac", "mp3", "ogg", "oga"} {
				if strings.HasSuffix(low, "."+ext) {
					format = ext
				}
			}
			if format == "" {
				continue
			}
			qual := strings.ToUpper(format)
			if format == "flac" {
				qual = quality(name)
			} else if format == "mp3" || format == "ogg" || format == "oga" {
				qual += " (lossy)"
			}
			title := s(f["title"])
			if title == "" {
				title = s(doc["title"])
			}
			t := atmosTrack(ident+"/"+name, title, s(doc["creator"]), s(doc["title"]),
				"https://archive.org/download/"+url.PathEscape(ident)+"/"+url.PathEscape(name),
				format, qual, immersive, layout, format, decoder,
				strings.HasPrefix(immersive, "Binaural"), false,
				"Creative Commons / public domain per licenseurl item", lic,
				"https://archive.org/details/"+url.PathEscape(ident), "internet-archive", 2)
			t["duration"] = duration(f["length"])
			t["artworkURL"] = "https://archive.org/services/img/" + url.PathEscape(ident)
			out = append(out, t)
			if n++; n >= 3 || len(out) >= limit {
				break
			}
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// --- Link-out katalog imersif komersial (tidak di-crawl) -------------------
func atmosLinkOuts(q string) []Track {
	eq := url.QueryEscape(strings.TrimSpace(q))
	cats := []struct {
		id, title, artist, link, immersive, layout, codec, decoder string
	}{
		{"linkout:immersive-audio-album", "Immersive Audio Album — katalog download Atmos/Auro-3D",
			"Immersive Audio Album", "https://immersiveaudioalbum.com/",
			"Dolby Atmos / Auro-3D (per album)", "object-based / 9.1 Auro",
			"Dolby TrueHD Atmos (MKV) / Auro-3D FLAC", "decoder Atmos/Auro-3D (AVR); beli & unduh di toko resmi"},
		{"linkout:2l", "2L Music Store — Atmos, Auro-3D, DXD",
			"2L (Lindberg Lyd)", "https://shop.2l.no/",
			"Dolby Atmos / Auro-3D (per album)", "object-based / 9.1 Auro",
			"E-AC-3 Atmos (MP4) / Auro-3D dalam FLAC 5.1", "decoder Atmos/Auro-3D; beli di toko resmi"},
		{"linkout:apple-music", "Apple Music — Spatial Audio / Dolby Atmos",
			"Apple", "https://music.apple.com/search?term=" + eq,
			"Dolby Atmos (Spatial Audio)", "object-based, render binaural/speaker",
			"E-AC-3 JOC / AAC spatial", "aplikasi Apple Music + perangkat Atmos; langganan"},
		{"linkout:tidal", "TIDAL — Dolby Atmos & Sony 360 Reality Audio",
			"TIDAL", "https://tidal.com/search?q=" + eq,
			"Dolby Atmos / 360 Reality Audio (per track)", "object-based",
			"E-AC-3 JOC / MPEG-H", "aplikasi TIDAL + perangkat pendukung; langganan"},
		{"linkout:amazon-music", "Amazon Music — Spatial Audio (Atmos & 360RA)",
			"Amazon", "https://music.amazon.com/search/" + eq,
			"Dolby Atmos / 360 Reality Audio (per track)", "object-based",
			"E-AC-3 JOC / MPEG-H", "aplikasi Amazon Music Unlimited + perangkat pendukung"},
		{"linkout:dtsx", "DTS:X — katalog & perangkat resmi",
			"DTS (Xperi)", "https://dts.com/dts-x/",
			"DTS:X (bukan Dolby Atmos)", "object-based",
			"DTS:X / DTS-HD MA", "decoder DTS:X (AVR/soundbar); konten Blu-ray/streaming resmi"},
		{"linkout:360ra", "Sony 360 Reality Audio — katalog resmi",
			"Sony", "https://electronics.sony.com/360-reality-audio",
			"360 Reality Audio (bukan Dolby Atmos)", "object-based (MPEG-H)",
			"MPEG-H 3D Audio", "aplikasi layanan mitra (TIDAL/Amazon) + headphone/speaker 360RA"},
		{"linkout:auro", "Auro-3D — katalog & perangkat resmi",
			"Auro Technologies", "https://www.auro-3d.com/",
			"Auro-3D (bukan Dolby Atmos)", "9.1 / 11.1 channel-based",
			"Auro-Codec dalam FLAC/PCM", "decoder Auro-3D (AVR); konten unduhan/Blu-ray resmi"},
	}
	out := make([]Track, 0, len(cats))
	for _, c := range cats {
		out = append(out, atmosTrack(c.id, c.title, c.artist, "Katalog imersif komersial (link-out)",
			"", "link", "Lihat katalog resmi; harga/langganan di sana",
			c.immersive, c.layout, c.codec, c.decoder,
			false, true,
			"Katalog komersial; tidak di-crawl, hak milik label/platform",
			"", c.link, "link-out", 1))
		// streamURL kosong: Stash tidak boleh mengira ini bisa diputar di sini.
		out[len(out)-1]["sourceURL"] = c.link
	}
	return out
}

func searchAtmos(q string, limit int) []Track {
	limit = clampLimit(limit, 20, 50)
	return cachedSearch("atmos", q, nil, limit, func() ([]Track, bool) {
		fns := []func() []Track{
			func() []Track { return searchDolbyDemos(q) },
			func() []Track { return searchFreesoundAmbisonics(q, 5) },
			func() []Track { return searchIAImmersive(q, 8) },
			func() []Track { return atmosLinkOuts(q) },
		}
		ex, partial := parallelDeadline(searchDeadline, fns...)
		tracks := merge(ex[0], ex[1:]...)
		sort.SliceStable(tracks, func(i, j int) bool {
			a, _ := tracks[i]["relevanceScore"].(float64)
			b, _ := tracks[j]["relevanceScore"].(float64)
			return a > b
		})
		if len(tracks) > limit {
			tracks = tracks[:limit]
		}
		return tracks, partial
	})
}

func manifestAtmos() map[string]any {
	return map[string]any{
		"id": "biezz.music-crawler.atmos", "name": "Music Crawler Imersif (Atmos/Ambisonics)",
		"version": "3.2.0", "resources": []string{"search", "resolve", "stream"},
		"allowDownloads": 0, "baseURL": baseURL + "/atmos",
		"description": "Audio imersif legal: demo resmi Dolby Atmos (butuh decoder Atmos, " +
			"tidak diputar sebagai Atmos di Stash), ambisonics/binaural CC dari Freesound " +
			"(bila FREESOUND_TOKEN) dan Internet Archive (licenseurl CC saja) — ambisonics " +
			"bukan Atmos — plus link-out katalog Immersive Audio Album, 2L, Apple, TIDAL, " +
			"Amazon, DTS:X, 360 Reality Audio, Auro-3D. 'Atmos Max' bukan format audio.",
		"settings": []any{map[string]any{
			"key": "format", "type": "select", "label": "Format Imersif", "default": "all",
			"options": []any{
				map[string]any{"value": "all", "label": "Semua format"},
				map[string]any{"value": "dolby-atmos", "label": "Dolby Atmos"},
				map[string]any{"value": "ambisonics", "label": "Ambisonics"},
				map[string]any{"value": "binaural", "label": "Binaural"},
			},
		}},
	}
}
