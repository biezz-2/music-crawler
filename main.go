// music-crawler: addon FLAC/non-FLAC legal untuk Stash/Laya.
// Go stdlib satu binary, hemat RAM: cache LRU kecil, respons upstream
// dibatasi, streaming chunk, GOMEMLIMIT diset integrator (64MiB).
package main

import (
	"container/list"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboard []byte

type Track map[string]any

var baseURL = envOr("PUBLIC_BASE_URL", "https://music-crawler.biezz.my.id")

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func s(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = s(e)
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(x)
	}
}
func arr(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}
func obj(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
func clampLimit(n, def, max int) int {
	if n <= 0 {
		n = def
	}
	if n > max {
		n = max
	}
	return n
}

// --- cache LRU kecil -------------------------------------------------------
type centry struct {
	key string
	exp time.Time
	val any
}
type lru struct {
	mu   sync.Mutex
	max  int
	ll   *list.List
	m    map[string]*list.Element
	hits int
	miss int
}

func newLRU(max int) *lru { return &lru{max: max, ll: list.New(), m: map[string]*list.Element{}} }
func (c *lru) get(k string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		en := e.Value.(*centry)
		if time.Now().Before(en.exp) {
			c.ll.MoveToFront(e)
			c.hits++
			return en.val, true
		}
		c.ll.Remove(e)
		delete(c.m, k)
	}
	c.miss++
	return nil, false
}
func (c *lru) put(k string, v any, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		en := e.Value.(*centry)
		en.val, en.exp = v, time.Now().Add(ttl)
		c.ll.MoveToFront(e)
		return
	}
	c.m[k] = c.ll.PushFront(&centry{k, time.Now().Add(ttl), v})
	for c.ll.Len() > c.max {
		back := c.ll.Back()
		delete(c.m, back.Value.(*centry).key)
		c.ll.Remove(back)
	}
}
func (c *lru) stats() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{"entries": c.ll.Len(), "max": c.max, "hits": c.hits, "misses": c.miss}
}

var cache = newLRU(128)
var client = &http.Client{Timeout: 8 * time.Second}

// Deadline total satu search: provider lambat tidak menahan respons;
// hasil parsial yang sudah masuk dikembalikan.
const searchDeadline = 8 * time.Second

const ua = "music-crawler/3.0 (+https://music-crawler.biezz.my.id)"

func getBytes(u string, ttl time.Duration, headers map[string]string) ([]byte, error) {
	if v, ok := cache.get(u); ok {
		return v.([]byte), nil
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("upstream %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if ttl > 0 && len(body) < 256<<10 { // body besar (metadata IA) jangan ditahan di RAM
		cache.put(u, body, ttl)
	}
	return body, nil
}
func getJSON(u string, ttl time.Duration) (any, error) {
	b, err := getBytes(u, ttl, map[string]string{"Accept": "application/json"})
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// --- Internet Archive ------------------------------------------------------
var collections = []string{"etree", "netlabels", "78rpm", "georgeblood", "taperssection", "opensource_audio"}
var collSet = map[string]bool{}
var pre1923 = map[string]bool{"78rpm": true, "georgeblood": true}

func init() {
	for _, c := range collections {
		collSet[c] = true
	}
}
func parseCollections(raw string) []string {
	var out []string
	for _, c := range strings.Split(raw, ",") {
		c = strings.TrimSpace(strings.ToLower(c))
		if c == "all" {
			return nil
		}
		if collSet[c] {
			out = append(out, c)
		}
	}
	return out
}

var termRe = regexp.MustCompile(`[^\w\- ]+`)
var tokRe = regexp.MustCompile(`\w+`)

func buildQuery(q string, colls []string, kind string, hiRes bool) string {
	fmtPart := `format:"Flac"`
	if hiRes {
		// Kandidat resolusi tertinggi: tanpa query khusus ini hasil
		// teratas unduhan (sering 16-bit) menenggelamkan item 24-bit.
		fmtPart = `format:"24bit Flac"`
	}
	if kind != "flac" {
		fmtPart = `(format:"VBR MP3" OR format:"Ogg Vorbis")`
	}
	parts := []string{"(mediatype:audio OR mediatype:etree)", fmtPart}
	if len(colls) > 0 {
		var hist, rest []string
		for _, c := range colls {
			if pre1923[c] {
				hist = append(hist, "collection:"+c)
			} else {
				rest = append(rest, "collection:"+c)
			}
		}
		var groups []string
		if len(hist) > 0 {
			groups = append(groups, "(("+strings.Join(hist, " OR ")+") AND date:[* TO 1922])")
		}
		if len(rest) > 0 {
			groups = append(groups, "("+strings.Join(rest, " OR ")+")")
		}
		parts = append(parts, "("+strings.Join(groups, " OR ")+")")
	}
	for _, w := range strings.Fields(q) {
		t := strings.TrimSpace(termRe.ReplaceAllString(w, " "))
		if t != "" {
			parts = append(parts, "(title:("+t+") OR creator:("+t+"))")
		}
	}
	return strings.Join(parts, " AND ")
}
func tokens(x string) map[string]bool {
	m := map[string]bool{}
	for _, t := range tokRe.FindAllString(strings.ToLower(x), -1) {
		m[t] = true
	}
	return m
}
func relevance(q string, doc map[string]any, trackTitle, filename string, hasLic bool) float64 {
	qt := tokens(q)
	score := 0.0
	if len(qt) > 0 {
		for _, pair := range []struct {
			txt string
			w   float64
		}{{s(doc["creator"]), 3}, {s(doc["title"]), 2}, {trackTitle, 2}} {
			tt := tokens(pair.txt)
			n := 0
			for t := range qt {
				if tt[t] {
					n++
				}
			}
			score += pair.w * float64(n) / float64(len(qt))
			if ph := strings.ToLower(strings.TrimSpace(q)); ph != "" && strings.Contains(strings.ToLower(pair.txt), ph) {
				score += pair.w
			}
		}
	}
	if d, ok := doc["downloads"].(float64); ok {
		score += math.Min(math.Log10(d+1), 6) * 0.25
	}
	// Kualitas resolusi bukan relevansi: ranking FLAC menanganinya
	// terpisah sesudah gerbang ambang (lihat sortFlacTracks).
	_ = filename
	if hasLic {
		score += 0.1
	}
	return math.Round(score*10000) / 10000
}
func duration(v any) any {
	str := s(v)
	if str == "" {
		return nil
	}
	parts := strings.Split(str, ":")
	total, mult := 0.0, 1.0
	for i := len(parts) - 1; i >= 0; i-- {
		f, err := strconv.ParseFloat(parts[i], 64)
		if err != nil {
			return nil
		}
		total += f * mult
		mult *= 60
	}
	return total
}
func quality(name string) string {
	return parseFlacSpec(name).Label
}

func iaSearch(q string, colls []string, limit int, kind string, hiRes bool) []Track {
	limit = clampLimit(limit, 20, 50)
	// Sedikit dokumen saja: tiap dokumen berisi banyak track dan
	// metadata-nya mahal; kandidat hi-res cukup 6 dokumen teratas
	// agar tiba sebelum deadline search.
	rows := 10
	if kind == "flac" {
		rows = 6 // normal + hi-res = beban metadata setara satu search lama
	}
	p := url.Values{"q": {buildQuery(q, colls, kind, hiRes)}, "rows": {strconv.Itoa(rows)},
		"sort[]": {"downloads desc"}, "output": {"json"}}
	for _, f := range []string{"identifier", "title", "creator", "collection", "licenseurl", "downloads", "date"} {
		p.Add("fl[]", f)
	}
	data, err := getJSON("https://archive.org/advancedsearch.php?"+p.Encode(), time.Hour)
	if err != nil {
		return nil
	}
	docs := arr(obj(obj(data)["response"])["docs"])
	type res struct {
		doc  map[string]any
		meta map[string]any
	}
	results := make([]res, len(docs))
	workers := 4
	if hiRes {
		workers = 6
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, d := range docs {
		wg.Add(1)
		go func(i int, doc map[string]any) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			meta, err := getJSON("https://archive.org/metadata/"+url.PathEscape(s(doc["identifier"])), 24*time.Hour)
			if err == nil {
				results[i] = res{doc, obj(meta)}
			}
		}(i, obj(d))
	}
	wg.Wait()
	var tracks []Track
	for _, r := range results {
		if r.meta == nil {
			continue
		}
		ident := s(r.doc["identifier"])
		md := obj(r.meta["metadata"])
		lic := s(r.doc["licenseurl"])
		if lic == "" {
			lic = s(md["licenseurl"])
		}
		coll := s(r.doc["collection"])
		if coll == "" {
			coll = s(md["collection"])
		}
		if i := strings.Index(coll, ","); i > 0 {
			coll = coll[:i] // daftar fav-* IA bisa ribuan, jangan bawa ke respons/cache
		}
		artist := s(r.doc["creator"])
		if artist == "" {
			artist = s(md["creator"])
		}
		album := s(r.doc["title"])
		if album == "" {
			album = s(md["title"])
		}
		for _, fv := range arr(r.meta["files"]) {
			f := obj(fv)
			name := s(f["name"])
			low := strings.ToLower(name)
			var format, qual string
			var spec flacSpec
			switch {
			case kind == "flac" && strings.HasSuffix(low, ".flac"):
				format = "flac"
				spec = parseFlacSpec(s(f["format"]), name, ident)
				qual = spec.Label
			case kind != "flac" && strings.HasSuffix(low, ".mp3"):
				format, qual = "mp3", "MP3 (lossy)"
			case kind != "flac" && (strings.HasSuffix(low, ".ogg") || strings.HasSuffix(low, ".oga")):
				format, qual = "ogg", "Ogg Vorbis (lossy)"
			default:
				continue
			}
			title := s(f["title"])
			if title == "" {
				title = strings.TrimSpace(regexp.MustCompile(`[-_]+`).ReplaceAllString(strings.TrimSuffix(name, "."+format), " "))
			}
			track := Track{
				"id": ident + "/" + name, "title": title, "artist": artist, "album": album,
				"duration": duration(f["length"]), "format": format, "audioQuality": qual,
				"artworkURL": "https://archive.org/services/img/" + url.PathEscape(ident),
				"streamURL":  "https://archive.org/download/" + url.PathEscape(ident) + "/" + url.PathEscape(name),
				"licenseURL": lic, "sourceURL": "https://archive.org/details/" + url.PathEscape(ident),
				"collection": coll, "relevanceScore": relevance(q, r.doc, title, name, lic != ""),
			}
			if format == "flac" {
				bitrate := 0
				if size, ok := metaNum(f["size"]); ok {
					if dur, ok := duration(f["length"]).(float64); ok && dur > 0 {
						bitrate = int(size * 8 / dur / 1000)
					}
				}
				applyFlacSpec(track, spec, bitrate)
			}
			tracks = append(tracks, track)
		}
	}
	if kind == "flac" {
		sortFlacTracks(tracks)
	} else {
		sort.SliceStable(tracks, func(i, j int) bool {
			return tracks[i]["relevanceScore"].(float64) > tracks[j]["relevanceScore"].(float64)
		})
	}
	if len(tracks) > limit {
		tracks = tracks[:limit]
	}
	return tracks
}

func merge(base []Track, extras ...[]Track) []Track {
	seen := map[string]bool{}
	for _, t := range base {
		seen[s(t["streamURL"])+s(t["id"])] = true
	}
	for _, ex := range extras {
		for _, t := range ex {
			k := s(t["streamURL"]) + s(t["id"])
			if !seen[k] {
				if _, ok := t["relevanceScore"]; !ok {
					t["relevanceScore"] = 1.0
				}
				base = append(base, t)
				seen[k] = true
			}
		}
	}
	return base
}

// parallelDeadline menjalankan semua provider bersamaan dan berhenti
// menunggu sesudah deadline; slot yang belum selesai nil (hasil parsial).
// Goroutine yang tertinggal selesai sendiri (client timeout 8s) dan
// mengisi cache upstream untuk search berikutnya.
func parallelDeadline(deadline time.Duration, fns ...func() []Track) ([][]Track, bool) {
	type slot struct {
		i      int
		tracks []Track
	}
	ch := make(chan slot, len(fns))
	for i, fn := range fns {
		go func(i int, fn func() []Track) { ch <- slot{i, fn()} }(i, fn)
	}
	out := make([][]Track, len(fns))
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	for done := 0; done < len(fns); done++ {
		select {
		case s := <-ch:
			out[s.i] = s.tracks
		case <-timer.C:
			return out, true
		}
	}
	return out, false
}

// cachedSearch: cache hasil search utuh (kunci kind+q+collections+limit).
// Hasil parsial (deadline) di-cache lebih singkat agar provider lambat
// sempat ikut pada search berikutnya.
func cachedSearch(kind, q string, colls []string, limit int, run func() ([]Track, bool)) []Track {
	key := "search:" + kind + "|" + strings.ToLower(q) + "|" + strings.Join(colls, ",") + "|" + strconv.Itoa(limit)
	if v, ok := cache.get(key); ok {
		if tracks, ok := v.([]Track); ok {
			return tracks
		}
	}
	tracks, partial := run()
	debug.FreeOSMemory() // kembalikan heap search ke OS, RSS tetap kecil
	if len(tracks) > 0 {
		ttl := 10 * time.Minute
		if partial {
			ttl = 2 * time.Minute
		}
		cache.put(key, tracks, ttl)
	}
	return tracks
}

func searchFlac(q string, colls []string, limit int) []Track {
	return cachedSearch("flac", q, colls, limit, func() ([]Track, bool) {
		fns := []func() []Track{
			func() []Track { return iaSearch(q, colls, limit, "flac", false) },
			func() []Track { return iaSearch(q, colls, limit, "flac", true) },
		}
		if q != "" && len(colls) == 0 {
			fns = append(fns,
				func() []Track { return searchWikimedia(q, min(5, limit)) },
				func() []Track { return searchSubsonic(q, min(5, limit)) },
			)
		}
		ex, partial := parallelDeadline(searchDeadline, fns...)
		tracks := merge(ex[0], ex[1:]...)
		sortFlacTracks(tracks)
		if len(tracks) > limit {
			tracks = tracks[:limit]
		}
		return tracks, partial
	})
}
func searchNonFlac(q string, colls []string, limit int) []Track {
	return cachedSearch("non-flac", q, colls, limit, func() ([]Track, bool) {
		fns := []func() []Track{func() []Track { return iaSearch(q, colls, limit, "music", false) }}
		if q != "" {
			fns = append(fns,
				func() []Track { return searchCCMixter(q, 5) },
				func() []Track { return searchAudius(q, 5) },
				func() []Track { return searchLibriVox(q, 5) },
				func() []Track { return searchIABooks(q, 5) },
				func() []Track { return searchLOC(q, 5) },
				func() []Track { return searchEuropeana(q, 5) },
				func() []Track { return searchGallica(q, 5) },
				func() []Track { return searchJamendo(q, 5) },
				func() []Track { return searchPodcastIndex(q, 5) },
				func() []Track { return searchBritishLibrary(q, 5) },
				func() []Track { return linkOutTracks(q) },
			)
		}
		ex, partial := parallelDeadline(searchDeadline, fns...)
		tracks := merge(ex[0], ex[1:]...)
		if len(tracks) > limit {
			tracks = tracks[:limit]
		}
		return tracks, partial
	})
}

func resolveBestTrack(tracks []Track, title, artist string) Track {
	if len(tracks) == 0 {
		return nil
	}
	titleToks := tokens(title)
	artistToks := tokens(artist)
	var best Track
	bestMatch := -1.0
	bestQual := -1
	for _, t := range tracks {
		if lo, ok := t["linkOut"].(bool); ok && lo {
			continue
		}
		if p, ok := t["playableInStash"].(bool); ok && !p {
			continue
		}
		if s(t["streamURL"]) == "" && s(t["id"]) == "" {
			continue
		}
		tt := tokens(s(t["title"]) + " " + s(t["album"]))
		at := tokens(s(t["artist"]))
		titleHits := 0
		for tok := range titleToks {
			if tt[tok] {
				titleHits++
			}
		}
		artistHits := 0
		for tok := range artistToks {
			if at[tok] || tt[tok] {
				artistHits++
			}
		}
		if len(titleToks) > 0 && titleHits == 0 {
			continue
		}
		if len(titleToks) == 0 && len(artistToks) > 0 && artistHits == 0 {
			continue
		}
		matchScore := 0.0
		if len(titleToks) > 0 {
			matchScore += 2.0 * float64(titleHits) / float64(len(titleToks))
		}
		if len(artistToks) > 0 {
			matchScore += 1.0 * float64(artistHits) / float64(len(artistToks))
		}
		qual := trackQualityScore(t)
		if best == nil || matchScore > bestMatch || (matchScore == bestMatch && qual > bestQual) {
			best, bestMatch, bestQual = t, matchScore, qual
		}
	}
	return best
}

func streamInfo(tid string) map[string]any {
	switch {
	case strings.HasPrefix(tid, "wikimedia:"):
		return resolveWikimedia(tid)
	case strings.HasPrefix(tid, "subsonic:"):
		return map[string]any{"url": baseURL + "/subsonic/stream/" + url.PathEscape(strings.TrimPrefix(tid, "subsonic:")),
			"format": "flac", "codec": "flac", "container": "flac", "manifest": "none",
			"encrypted": false, "quality": "FLAC (Subsonic)"}
	case strings.HasPrefix(tid, "dolby:"):
		for _, d := range dolbyDemos {
			if d.id == tid {
				return map[string]any{"url": d.file, "format": "mp4", "codec": "eac3_joc",
					"container": "mp4", "manifest": "none", "encrypted": false,
					"quality":         "Dolby Atmos (E-AC-3 JOC) " + d.layout + " — butuh decoder Atmos",
					"immersiveFormat": "Dolby Atmos", "layout": d.layout,
					"decoderRequired": "decoder Dolby Atmos", "playableInStash": false}
			}
		}
		return nil
	case strings.HasPrefix(tid, "linkout:"), strings.HasPrefix(tid, "freesound:"):
		return nil // link-out/preview: streamURL di hasil search, bukan endpoint stream
	case strings.HasPrefix(tid, "librivox:"):
		return resolveLibriVox(tid)
	}
	ident, name, ok := strings.Cut(tid, "/")
	low := strings.ToLower(name)
	if !ok || ident == "" {
		return nil
	}
	var format string
	switch {
	case strings.HasSuffix(low, ".flac"):
		format = "flac"
	case strings.HasSuffix(low, ".mp3"):
		format = "mp3"
	case strings.HasSuffix(low, ".ogg"), strings.HasSuffix(low, ".oga"):
		format = "ogg"
	default:
		return nil
	}
	qual := strings.ToUpper(format) + " (lossy)"
	out := map[string]any{
		"url":    "https://archive.org/download/" + url.PathEscape(ident) + "/" + url.PathEscape(name),
		"format": format, "codec": format, "container": format, "manifest": "none",
		"encrypted": false,
		"sourceURL": "https://archive.org/details/" + url.PathEscape(ident)}
	if format == "flac" {
		// Format file IA ("24bit Flac") sering satu-satunya sinyal
		// resolusi; nama/identifier mengisi kekosongan. Fail-soft.
		fileFormat := ""
		if meta, err := getJSON("https://archive.org/metadata/"+url.PathEscape(ident), 24*time.Hour); err == nil {
			for _, fv := range arr(obj(meta)["files"]) {
				if f := obj(fv); s(f["name"]) == name {
					fileFormat = s(f["format"])
					break
				}
			}
		}
		spec := parseFlacSpec(fileFormat, name, ident)
		qual = spec.Label
		out["qualityScore"] = spec.Score
		if spec.BitDepth > 0 {
			out["bitDepth"] = spec.BitDepth
		}
		if spec.SampleRateHz > 0 {
			out["sampleRate"] = spec.SampleRateHz
			out["sampleRateHz"] = spec.SampleRateHz
		}
	}
	out["quality"] = qual + " (Internet Archive)"
	return out
}

// --- HTTP ------------------------------------------------------------------

// securityHeaders memasang 6 header keamanan di semua respons (dashboard,
// JSON, redirect cover, proxy). CSP disesuaikan dashboard: script/style
// inline, fetch same-origin, sampul dan audio dari provider https.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; "+
			"style-src 'unsafe-inline'; img-src 'self' https: data:; media-src https:; "+
			"connect-src 'self' https://music-crawler.biezz.my.id; base-uri 'none'; "+
			"form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "accelerometer=(), camera=(), geolocation=(), "+
			"gyroscope=(), magnetometer=(), microphone=(), payment=(), usb=()")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}
func manifest(id, name, path, desc string, withQuality bool) map[string]any {
	opts := []any{map[string]any{"value": "all", "label": "Semua koleksi"}}
	for _, c := range collections {
		opts = append(opts, map[string]any{"value": c, "label": c})
	}
	settings := []any{}
	if withQuality {
		settings = append(settings, map[string]any{
			"key": "quality", "type": "select", "label": "Kualitas Audio", "default": "flac",
			"options": []any{map[string]any{"value": "flac", "label": "FLAC (lossless)"}},
		})
	}
	settings = append(settings, map[string]any{
		"key": "collection", "type": "select", "label": "Koleksi", "default": "all",
		"options": opts,
	})
	return map[string]any{"id": id, "name": name, "version": "3.2.0",
		"resources": []string{"search", "resolve", "stream"}, "allowDownloads": 1,
		"baseURL": baseURL + path, "description": desc, "settings": settings}
}

var sem = make(chan struct{}, 16)

func handler(w http.ResponseWriter, r *http.Request) {
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	default:
		writeJSON(w, 503, map[string]any{"error": "sibuk"})
		return
	}
	path := r.URL.Path
	qs := r.URL.Query()
	legacy := strings.HasPrefix(strings.ToLower(r.Host), "flac.")
	switch {
	case path == "/" && !legacy:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(dashboard)))
		if r.Method != "HEAD" {
			w.Write(dashboard)
		}
	case path == "/manifest.json" || path == "/" || path == "/flac" || path == "/flac/" || path == "/flac/manifest.json":
		writeJSON(w, 200, manifest("biezz.music-crawler.flac", "Music Crawler FLAC", "/flac",
			"FLAC legal: Internet Archive, Wikimedia Commons, Subsonic milik user bila dikonfigurasi.", true))
	case path == "/atmos" || path == "/atmos/" || path == "/atmos/manifest.json":
		writeJSON(w, 200, manifestAtmos())
	case path == "/non-flac" || path == "/non-flac/" || path == "/non-flac/manifest.json" ||
		path == "/music" || path == "/music/" || path == "/music/manifest.json":
		writeJSON(w, 200, manifest("biezz.music-crawler.music", "Music Crawler (non-FLAC)", "/non-flac",
			"Audio legal non-FLAC: Internet Archive, ccMixter, Audius, LibriVox, LOC, Europeana, Gallica, Jamendo, Podcast Index; label format jujur.", false))
	case path == "/search" || path == "/flac/search" || path == "/non-flac/search" || path == "/music/search" || path == "/atmos/search":
		q := strings.TrimSpace(qs.Get("q"))
		colls := parseCollections(qs.Get("collection"))
		limit, _ := strconv.Atoi(qs.Get("limit"))
		limit = clampLimit(limit, 20, 50)
		if q == "" && len(colls) == 0 && path != "/atmos/search" {
			writeJSON(w, 200, map[string]any{"tracks": []Track{}})
			return
		}
		var tracks []Track
		if path == "/atmos/search" {
			tracks = searchAtmos(q, limit)
		} else if strings.HasPrefix(path, "/non-flac") || strings.HasPrefix(path, "/music") {
			tracks = searchNonFlac(q, colls, limit)
		} else {
			tracks = searchFlac(q, colls, limit)
		}
		if tracks == nil {
			tracks = []Track{}
		}
		writeJSON(w, 200, map[string]any{"tracks": tracks})
	case path == "/resolve" || path == "/flac/resolve" || path == "/non-flac/resolve" || path == "/music/resolve" || path == "/atmos/resolve":
		title := strings.TrimSpace(qs.Get("title"))
		artist := strings.TrimSpace(qs.Get("artist"))
		q := strings.TrimSpace(qs.Get("q"))
		if q == "" {
			if artist != "" && title != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(artist)) {
				q = artist + " " + title
			} else if title != "" {
				q = title
			} else {
				q = artist
			}
		}
		if q == "" {
			writeJSON(w, 200, map[string]any{"item": nil})
			return
		}
		colls := parseCollections(qs.Get("collection"))
		var tracks []Track
		if path == "/atmos/resolve" {
			tracks = searchAtmos(q, 10)
		} else if strings.HasPrefix(path, "/non-flac") || strings.HasPrefix(path, "/music") {
			tracks = searchNonFlac(q, colls, 10)
		} else {
			tracks = searchFlac(q, colls, 10)
		}
		writeJSON(w, 200, map[string]any{"item": resolveBestTrack(tracks, title, artist)})
	case strings.Contains(path, "/stream/"):
		tid := path[strings.Index(path, "/stream/")+len("/stream/"):]
		info := streamInfo(tid)
		if info == nil {
			writeJSON(w, 404, map[string]any{"error": "id tidak valid"})
			return
		}
		writeJSON(w, 200, info)
	case strings.HasPrefix(path, "/subsonic/stream/"):
		if !proxySubsonic(w, r, "stream", strings.TrimPrefix(path, "/subsonic/stream/")) {
			writeJSON(w, 404, map[string]any{"error": "subsonic tidak dikonfigurasi"})
		}
	case strings.HasPrefix(path, "/subsonic/cover/"):
		if !proxySubsonic(w, r, "cover", strings.TrimPrefix(path, "/subsonic/cover/")) {
			writeJSON(w, 404, map[string]any{"error": "subsonic tidak dikonfigurasi"})
		}
	case strings.HasPrefix(path, "/cover/"):
		cover(w, strings.TrimPrefix(path, "/cover/"))
	case path == "/meta/search":
		q, artist := strings.TrimSpace(qs.Get("q")), strings.TrimSpace(qs.Get("artist"))
		if q == "" {
			writeJSON(w, 400, map[string]any{"error": "q wajib"})
			return
		}
		out := map[string]any{"query": q, "artist": artist,
			"deezer": deezerSearchTrack(q, artist), "musicbrainz": mbSearchRecording(q, artist)}
		if mb := obj(out["musicbrainz"]); s(mb["releaseMbid"]) != "" {
			out["coverArtURL"] = coverArtURL(s(mb["releaseMbid"]))
		}
		writeJSON(w, 200, out)
	case strings.HasPrefix(path, "/meta/isrc/"):
		mb := mbLookupISRC(strings.TrimPrefix(path, "/meta/isrc/"))
		if mb == nil {
			writeJSON(w, 404, map[string]any{"error": "ISRC tidak ditemukan"})
			return
		}
		if s(mb["releaseMbid"]) != "" {
			mb["coverArtURL"] = coverArtURL(s(mb["releaseMbid"]))
		}
		writeJSON(w, 200, mb)
	case strings.HasPrefix(path, "/meta/related/"):
		artist := strings.TrimPrefix(path, "/meta/related/")
		writeJSON(w, 200, map[string]any{"artist": artist, "related": relatedArtists(artist, 10)})
	case path == "/health":
		writeJSON(w, 200, map[string]any{"ok": true, "version": "3.2.0", "runtime": "go",
			"baseURL": baseURL, "collections": collections,
			"providers": map[string]any{
				"internetArchive": true, "wikimedia": true, "ccmixter": true, "audius": true,
				"librivox": true, "loc": true, "gallica": true,
				"europeanaConfigured":    os.Getenv("EUROPEANA_API_KEY") != "",
				"jamendoConfigured":      os.Getenv("JAMENDO_CLIENT_ID") != "",
				"podcastIndexConfigured": os.Getenv("PODCASTINDEX_API_KEY") != "",
				"subsonicConfigured":     os.Getenv("SUBSONIC_URL") != "",
				"dolbyDemo":              true, "iaImmersive": true,
				"freesoundConfigured": os.Getenv("FREESOUND_TOKEN") != "",
				"enrich":              true},
			"routes": []string{"/", "/flac/", "/non-flac/", "/atmos/", "/cover/{provider}/{id}",
				"/meta/search", "/meta/isrc/{isrc}", "/meta/related/{artist}"},
			"cache": cache.stats()})
	default:
		writeJSON(w, 404, map[string]any{"error": "not found"})
	}
}

var (
	iaIDRe = regexp.MustCompile(`^[\w.\-]+$`)
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
)

func cover(w http.ResponseWriter, rest string) {
	provider, cid, _ := strings.Cut(rest, "/")
	switch {
	case provider == "ia" && iaIDRe.MatchString(cid):
		http.Redirect(w, &http.Request{}, "https://archive.org/services/img/"+url.PathEscape(cid), 302)
	case provider == "caa" && uuidRe.MatchString(cid):
		w.Header().Set("Location", "https://coverartarchive.org/release/"+cid+"/front-500")
		w.WriteHeader(302)
	case provider == "deezer" && cid != "":
		data, err := getJSON("https://api.deezer.com/track/"+url.PathEscape(cid), 24*time.Hour)
		coverURL := ""
		if err == nil {
			coverURL = s(obj(obj(data)["album"])["cover_big"])
		}
		if coverURL == "" {
			writeJSON(w, 404, map[string]any{"error": "cover tidak ditemukan"})
			return
		}
		w.Header().Set("Location", coverURL)
		w.WriteHeader(302)
	case provider == "subsonic":
		if !proxySubsonic(w, &http.Request{}, "cover", cid) {
			writeJSON(w, 404, map[string]any{"error": "subsonic tidak dikonfigurasi"})
		}
	default:
		writeJSON(w, 404, map[string]any{"error": "provider/id cover tidak valid"})
	}
}

func main() {
	port := envOr("PORT", "8097")
	srv := &http.Server{Addr: "0.0.0.0:" + port, Handler: securityHeaders(http.HandlerFunc(handler)),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	fmt.Printf("music-crawler go di http://0.0.0.0:%s (%s)\n", port, baseURL)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
