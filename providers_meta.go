package main

// Provider metadata + Wikimedia Commons + Subsonic untuk addon FLAC.
// Port dari enrich.py, providers_wikimedia.py, providers_subsonic.py.
// Stdlib only. Semua kegagalan jaringan fail-soft: return kosong/nil,
// tidak pernah menggagalkan search utama.
//
// Helper dari main.go yang diasumsikan:
//   type Track map[string]any
//   func getJSON(url string, ttl time.Duration) (any, error)
//   func s(v any) string
//   func arr(v any) []any
//   func obj(v any) map[string]any
//   var baseURL string
//
// Catatan: obj() mengembalikan map kosong (bukan nil) untuk non-objek,
// jadi semua cek keberadaan objek di file ini memakai len(...) == 0.
//
// User-Agent deskriptif (kebijakan Wikimedia/MusicBrainz) dipasang getJSON
// di main.go; file ini tidak membuat request JSON sendiri kecuali Subsonic
// (URL-nya mengandung auth, tidak boleh masuk cache getJSON).

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wmAPI  = "https://commons.wikimedia.org/w/api.php"
	mbAPI  = "https://musicbrainz.org/ws/2"
	caaAPI = "https://coverartarchive.org"
	dzAPI  = "https://api.deezer.com"
)

// metaNum membaca angka JSON (float64 dari encoding/json) secara aman.
func metaNum(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

// metaStrOrNil: string kosong -> nil (setara None di Python).
func metaStrOrNil(v any) any {
	if str := s(v); str != "" {
		return str
	}
	return nil
}

// ---------------------------------------------------------------------------
// Wikimedia Commons: file FLAC berlisensi bebas (CC0/PD/CC BY/BY-SA).
// ---------------------------------------------------------------------------

// Prefix lisensi yang diizinkan (setelah normalisasi huruf kecil).
var wmAllowedPrefixes = []string{"cc0", "public domain", "pd", "cc by"}

// Penanda yang membatalkan izin walau prefix cocok (non-komersial/no-derivs).
var wmDeniedMarkers = []string{"-nc", "-nd", "noncommercial", "non-commercial", "no derivatives"}

// wmLicenseAllowed: true hanya untuk CC0 / Public Domain / CC BY(-SA);
// NC/ND ditolak.
func wmLicenseAllowed(licenseName string) bool {
	name := strings.ToLower(strings.TrimSpace(licenseName))
	if name == "" {
		return false
	}
	for _, marker := range wmDeniedMarkers {
		if strings.Contains(name, marker) {
			return false
		}
	}
	for _, prefix := range wmAllowedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

var wmHTMLTagRe = regexp.MustCompile(`<[^>]+>`)

func wmStripHTML(value string) string {
	if value == "" {
		return ""
	}
	text := wmHTMLTagRe.ReplaceAllString(value, " ")
	return strings.Join(strings.Fields(html.UnescapeString(text)), " ")
}

// wmExt membaca satu field extmetadata ({"value": ...}) sebagai teks bersih.
func wmExt(meta map[string]any, key string) string {
	entry := obj(meta[key])
	if len(entry) == 0 {
		return ""
	}
	return wmStripHTML(s(entry["value"]))
}

func wmIsFLAC(info map[string]any, title string) bool {
	mime := strings.ToLower(s(info["mime"]))
	name := strings.ToLower(title)
	if mime == "audio/flac" || mime == "audio/x-flac" {
		return true
	}
	// FLAC dalam kontainer Ogg (.oga) bermime audio/ogg; terima dari ekstensi
	// hanya bila mediatype-nya AUDIO agar tidak salah label format lain.
	if (strings.HasSuffix(name, ".flac") || strings.HasSuffix(name, ".oga")) &&
		strings.ToUpper(s(info["mediatype"])) == "AUDIO" {
		return true
	}
	return strings.HasSuffix(name, ".flac")
}

var wmExtSuffixRe = regexp.MustCompile(`(?i)\.(flac|oga|ogg|wav|mp3)$`)
var wmUnderscoreRe = regexp.MustCompile(`_+`)

func wmCleanTitle(title string) string {
	name := strings.TrimPrefix(title, "File:")
	name = wmExtSuffixRe.ReplaceAllString(name, "")
	return strings.TrimSpace(wmUnderscoreRe.ReplaceAllString(name, " "))
}

// wmGetJSON memanggil MediaWiki Action API. CirrusSearch Commons kadang
// membalas error too-busy/maxlag; retry terbatas dengan backoff pendek (0/0,5 dtk) agar tidak menahan search,
// jangan anggap hasil kosong. Error API lain langsung dikembalikan sebagai
// error agar pemanggil bisa fallback.
func wmGetJSON(params url.Values) (map[string]any, error) {
	params.Set("maxlag", "5")
	var lastErr error
	for attempt, delay := range []time.Duration{0, 500 * time.Millisecond} {
		if delay > 0 {
			time.Sleep(delay)
		}
		p := make(url.Values, len(params)+1)
		for k, vs := range params {
			p[k] = append([]string(nil), vs...)
		}
		if attempt > 0 {
			// getJSON meng-cache per URL; tanpa pembeda ini retry hanya
			// membaca respons error yang sama dari cache.
			p.Set("_retry", strconv.Itoa(attempt))
		}
		data, err := getJSON(wmAPI+"?"+p.Encode(), time.Hour)
		if err != nil {
			return nil, err
		}
		root := obj(data)
		if len(root) == 0 {
			return nil, fmt.Errorf("wikimedia: respons bukan objek JSON")
		}
		errObj := obj(root["error"])
		if len(errObj) == 0 {
			return root, nil
		}
		code := s(errObj["code"])
		lastErr = fmt.Errorf("wikimedia API error: %s", code)
		if code != "cirrussearch-too-busy-error" && code != "maxlag" {
			break
		}
	}
	return nil, lastErr
}

// wmTrackFromPage: satu page hasil API -> track, atau nil bila tidak lolos
// filter FLAC + lisensi.
func wmTrackFromPage(page map[string]any) Track {
	infos := arr(page["imageinfo"])
	if len(infos) == 0 {
		return nil
	}
	info := obj(infos[0])
	if len(info) == 0 {
		return nil
	}
	title := s(page["title"])
	if !wmIsFLAC(info, title) {
		return nil
	}
	meta := obj(info["extmetadata"])
	licenseName := wmExt(meta, "LicenseShortName")
	if !wmLicenseAllowed(licenseName) {
		return nil
	}
	artist := wmExt(meta, "Artist")
	if artist == "" {
		artist = wmExt(meta, "Credit")
	}
	if artist == "" {
		artist = "Wikimedia Commons"
	}
	// Atribusi Commons kadang sangat panjang (riwayat unggah); potong wajar.
	if runes := []rune(artist); len(runes) > 120 {
		artist = strings.TrimRight(string(runes[:117]), " ") + "..."
	}
	streamURL := strings.Split(s(info["url"]), "?")[0]
	if streamURL == "" {
		return nil
	}
	var duration any
	if d, ok := metaNum(info["duration"]); ok {
		duration = d
	}
	sourceURL := s(info["descriptionurl"])
	if sourceURL == "" {
		sourceURL = "https://commons.wikimedia.org/wiki/" +
			url.PathEscape(strings.ReplaceAll(title, " ", "_"))
	}
	track := Track{
		"id":         "wikimedia:" + title,
		"title":      wmCleanTitle(title),
		"artist":     artist,
		"album":      "Wikimedia Commons",
		"duration":   duration,
		"format":     "flac",
		"artworkURL": s(info["thumburl"]),
		"streamURL":  streamURL,
		"license":    licenseName,
		"licenseURL": wmExt(meta, "LicenseUrl"),
		"sourceURL":  sourceURL,
	}
	spec := mergeSpec(extractSpecAny(info["metadata"]), parseFlacSpec(title))
	bitrate := 0
	if size, ok := metaNum(info["size"]); ok {
		if dur, ok := duration.(float64); ok && dur > 0 {
			bitrate = int(size * 8 / dur / 1000)
		}
	}
	applyFlacSpec(track, spec, bitrate)
	return track
}

// searchWikimedia mencari file audio FLAC berlisensi bebas di Commons.
// CirrusSearch sibuk/down -> fallback prefixsearch judul file (tanpa
// Cirrus), filter FLAC/lisensi tetap sama. Gagal total -> slice kosong.
func searchWikimedia(q string, limit int) []Track {
	tracks := []Track{}
	q = strings.TrimSpace(q)
	if q == "" {
		return tracks
	}
	if limit <= 0 {
		limit = 20
	}
	fetch := limit * 3 // sebagian gugur di filter
	if fetch < limit {
		fetch = limit
	}
	if fetch > 50 {
		fetch = 50
	}
	common := url.Values{
		"action":        {"query"},
		"format":        {"json"},
		"formatversion": {"2"},
		"prop":          {"imageinfo"},
		"iiprop":        {"url|mime|size|mediatype|extmetadata|metadata"},
		"iiurlwidth":    {"500"},
	}
	search := make(url.Values, len(common)+4)
	for k, vs := range common {
		search[k] = vs
	}
	search.Set("generator", "search")
	search.Set("gsrsearch", q+" filetype:audio")
	search.Set("gsrnamespace", "6") // namespace File:
	search.Set("gsrlimit", strconv.Itoa(fetch))

	data, err := wmGetJSON(search)
	if err != nil {
		prefix := make(url.Values, len(common)+4)
		for k, vs := range common {
			prefix[k] = vs
		}
		prefix.Set("generator", "prefixsearch")
		prefix.Set("gpssearch", q)
		prefix.Set("gpsnamespace", "6")
		prefix.Set("gpslimit", strconv.Itoa(fetch))
		data, err = wmGetJSON(prefix)
		if err != nil {
			return tracks
		}
	}
	pages := arr(obj(data["query"])["pages"])
	// Urutan relevansi generator ada di field index.
	sort.SliceStable(pages, func(i, j int) bool {
		ii, _ := metaNum(obj(pages[i])["index"])
		jj, _ := metaNum(obj(pages[j])["index"])
		return ii < jj
	})
	for _, p := range pages {
		page := obj(p)
		if len(page) == 0 {
			continue
		}
		if track := wmTrackFromPage(page); track != nil {
			track["relevanceScore"] = relevance(q,
				map[string]any{"creator": s(track["artist"]), "title": s(track["album"])},
				s(track["title"]), s(track["id"]), s(track["licenseURL"]) != "")
			tracks = append(tracks, track)
			if len(tracks) >= limit {
				break
			}
		}
	}
	return tracks
}

// resolveWikimedia: id "wikimedia:File:..." -> dict stream, atau nil.
// Lisensi dan format diverifikasi ulang di sini, bukan percaya id saja.
func resolveWikimedia(id string) map[string]any {
	title := strings.TrimPrefix(id, "wikimedia:")
	if !strings.HasPrefix(title, "File:") {
		return nil
	}
	data, err := wmGetJSON(url.Values{
		"action":        {"query"},
		"format":        {"json"},
		"formatversion": {"2"},
		"titles":        {title},
		"prop":          {"imageinfo"},
		"iiprop":        {"url|mime|size|mediatype|extmetadata|metadata"},
	})
	if err != nil {
		return nil
	}
	pages := arr(obj(data["query"])["pages"])
	if len(pages) == 0 {
		return nil
	}
	page := obj(pages[0])
	if len(page) == 0 {
		return nil
	}
	track := wmTrackFromPage(page)
	if track == nil {
		return nil
	}
	streamURL := s(track["streamURL"])
	container := "flac"
	if strings.HasSuffix(strings.ToLower(streamURL), ".oga") {
		container = "ogg"
	}
	out := map[string]any{
		"url":        streamURL,
		"format":     "flac",
		"codec":      "flac",
		"container":  container,
		"manifest":   "none",
		"encrypted":  false,
		"quality":    s(track["audioQuality"]) + " (Wikimedia Commons)",
		"license":    track["license"],
		"licenseURL": track["licenseURL"],
		"sourceURL":  track["sourceURL"],
	}
	for _, k := range []string{"bitDepth", "sampleRateHz", "qualityScore", "bitrateKbps"} {
		if track[k] != nil {
			out[k] = track[k]
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// MusicBrainz + Cover Art Archive. Rate limit keras 1 req/detik per IP ->
// antrean global (mutex + jeda minimum 1.05 dtk). URL yang sudah pernah
// berhasil diambil dalam 24 jam dianggap ada di cache getJSON dan tidak
// mengantre (setara cek cache sebelum antre di enrich.py).
// ---------------------------------------------------------------------------

const mbMinInterval = 1050 * time.Millisecond

var (
	mbMu       sync.Mutex
	mbLast     time.Time
	mbSeenMu   sync.Mutex
	mbSeenURLs = map[string]time.Time{}
)

func mbCached(u string) bool {
	mbSeenMu.Lock()
	defer mbSeenMu.Unlock()
	t, ok := mbSeenURLs[u]
	return ok && time.Since(t) < 24*time.Hour
}

func mbMarkCached(u string) {
	mbSeenMu.Lock()
	defer mbSeenMu.Unlock()
	if len(mbSeenURLs) > 512 { // buang entri kedaluwarsa agar map tidak tumbuh
		for k, t := range mbSeenURLs {
			if time.Since(t) >= 24*time.Hour {
				delete(mbSeenURLs, k)
			}
		}
	}
	mbSeenURLs[u] = time.Now()
}

func mbGet(path string, params url.Values) (map[string]any, error) {
	params.Set("fmt", "json")
	u := mbAPI + path + "?" + params.Encode()
	if mbCached(u) {
		data, err := getJSON(u, 24*time.Hour)
		if err != nil {
			return nil, err
		}
		return obj(data), nil
	}
	mbMu.Lock()
	defer mbMu.Unlock()
	// Request identik mungkin baru selesai selagi kita mengantre.
	if mbCached(u) {
		data, err := getJSON(u, 24*time.Hour)
		if err != nil {
			return nil, err
		}
		return obj(data), nil
	}
	if wait := time.Until(mbLast.Add(mbMinInterval)); wait > 0 {
		time.Sleep(wait)
	}
	data, err := getJSON(u, 24*time.Hour)
	mbLast = time.Now()
	if err != nil {
		return nil, err
	}
	mbMarkCached(u)
	return obj(data), nil
}

func mbLuceneEscape(str string) string {
	var b strings.Builder
	for _, r := range str {
		if strings.ContainsRune(`+-!(){}[]^"~*?:\/`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func mbArtistCredit(rec map[string]any) string {
	names := []string{}
	for _, c := range arr(rec["artist-credit"]) {
		if credit := obj(c); len(credit) > 0 {
			names = append(names, s(credit["name"]))
		}
	}
	return strings.Join(names, ", ")
}

func mbRecordingResult(rec map[string]any, isrcs []any, score any) map[string]any {
	releases := arr(rec["releases"])
	var releaseMbid, album any
	if len(releases) > 0 {
		if rel := obj(releases[0]); len(rel) > 0 {
			releaseMbid = metaStrOrNil(rel["id"])
			album = metaStrOrNil(rel["title"])
		}
	}
	if isrcs == nil {
		isrcs = []any{}
	}
	return map[string]any{
		"mbid":        metaStrOrNil(rec["id"]),
		"title":       metaStrOrNil(rec["title"]),
		"artist":      mbArtistCredit(rec),
		"isrcs":       isrcs,
		"releaseMbid": releaseMbid,
		"album":       album,
		"score":       score,
	}
}

// mbSearchRecording mencari recording di MusicBrainz; terima skor >= 80,
// ambil skor tertinggi. Return {mbid,title,artist,isrcs,releaseMbid,album,
// score} atau nil.
func mbSearchRecording(title, artist string) map[string]any {
	if strings.TrimSpace(title) == "" {
		return nil
	}
	q := `recording:"` + mbLuceneEscape(title) + `"`
	if strings.TrimSpace(artist) != "" {
		q += ` AND artist:"` + mbLuceneEscape(artist) + `"`
	}
	data, err := mbGet("/recording", url.Values{
		"query": {q},
		"limit": {"5"},
	})
	if err != nil || len(data) == 0 {
		return nil
	}
	var best map[string]any
	bestScore := -1.0
	for _, r := range arr(data["recordings"]) {
		rec := obj(r)
		if len(rec) == 0 {
			continue
		}
		score, _ := metaNum(rec["score"])
		if score < 80 || score <= bestScore {
			continue
		}
		best = mbRecordingResult(rec, arr(rec["isrcs"]), score)
		bestScore = score
	}
	return best
}

var mbISRCStripRe = regexp.MustCompile(`[^A-Za-z0-9]`)

// mbLookupISRC: ISRC -> recording MusicBrainz (jalur paling pasti), atau nil.
func mbLookupISRC(isrc string) map[string]any {
	isrc = strings.ToUpper(mbISRCStripRe.ReplaceAllString(isrc, ""))
	if len(isrc) != 12 {
		return nil
	}
	data, err := mbGet("/isrc/"+isrc, url.Values{
		"inc": {"artist-credits+releases"},
	})
	if err != nil || len(data) == 0 {
		return nil
	}
	recs := arr(data["recordings"])
	if len(recs) == 0 {
		return nil
	}
	rec := obj(recs[0])
	if len(rec) == 0 {
		return nil
	}
	return mbRecordingResult(rec, []any{isrc}, 100)
}

// coverArtURL: URL Cover Art Archive front-500 per release MBID.
// 404 di sisi klien = tidak ada artwork; pemanggil harus punya fallback.
func coverArtURL(mbid string) string {
	if strings.TrimSpace(mbid) == "" {
		return ""
	}
	return caaAPI + "/release/" + mbid + "/front-500"
}

// ---------------------------------------------------------------------------
// Deezer: API publik tanpa key, server-side saja.
// ---------------------------------------------------------------------------

// deezerSearchTrack: track Deezer teratas untuk judul+artis:
// {deezerId,isrc,bpm,duration,album,cover,artist,title} atau nil.
func deezerSearchTrack(title, artist string) map[string]any {
	q := strings.TrimSpace(strings.Join(nonEmptyMeta(artist, title), " "))
	if q == "" {
		return nil
	}
	data, err := getJSON(dzAPI+"/search?"+url.Values{
		"q":     {q},
		"limit": {"5"},
	}.Encode(), time.Hour)
	if err != nil {
		return nil
	}
	items := arr(obj(data)["data"])
	if len(items) == 0 {
		return nil
	}
	t := obj(items[0])
	if len(t) == 0 {
		return nil
	}
	// ISRC tidak selalu ada di search; ambil detail track bila perlu.
	isrc := metaStrOrNil(t["isrc"])
	bpm := t["bpm"]
	if isrc == nil {
		if id, ok := metaNum(t["id"]); ok {
			detail, derr := getJSON(
				dzAPI+"/track/"+strconv.FormatInt(int64(id), 10), 24*time.Hour)
			if derr == nil {
				if d := obj(detail); len(d) > 0 {
					isrc = metaStrOrNil(d["isrc"])
					if v, present := d["bpm"]; present {
						bpm = v
					}
				}
			}
		}
	}
	album := obj(t["album"])
	artistObj := obj(t["artist"])
	return map[string]any{
		"deezerId": t["id"],
		"isrc":     isrc,
		"bpm":      bpm,
		"duration": t["duration"],
		"album":    metaStrOrNil(album["title"]),
		"cover":    metaStrOrNil(album["cover_big"]),
		"artist":   metaStrOrNil(artistObj["name"]),
		"title":    metaStrOrNil(t["title"]),
	}
}

func nonEmptyMeta(values ...string) []string {
	out := []string{}
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func dzArtistID(name string) (int64, bool) {
	if strings.TrimSpace(name) == "" {
		return 0, false
	}
	data, err := getJSON(dzAPI+"/search/artist?"+url.Values{
		"q":     {name},
		"limit": {"1"},
	}.Encode(), 24*time.Hour)
	if err != nil {
		return 0, false
	}
	items := arr(obj(data)["data"])
	if len(items) == 0 {
		return 0, false
	}
	id, ok := metaNum(obj(items[0])["id"])
	return int64(id), ok && id != 0
}

// relatedArtists via Deezer (tanpa key): [{name,deezerId,fans}].
func relatedArtists(name string, limit int) []any {
	out := []any{}
	if limit <= 0 {
		limit = 10
	}
	aid, ok := dzArtistID(name)
	if !ok {
		return out
	}
	data, err := getJSON(dzAPI+"/artist/"+strconv.FormatInt(aid, 10)+
		"/related?limit="+strconv.Itoa(limit), 24*time.Hour)
	if err != nil {
		return out
	}
	for _, a := range arr(obj(data)["data"]) {
		artist := obj(a)
		if len(artist) == 0 {
			continue
		}
		out = append(out, map[string]any{
			"name":     metaStrOrNil(artist["name"]),
			"deezerId": artist["id"],
			"fans":     artist["nb_fan"],
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// OpenSubsonic (Navidrome / Funkwhale / Ampache / Gonic / LMS).
//
// Kredensial HANYA dari environment server addon, tidak pernah diteruskan
// ke client: SUBSONIC_URL, SUBSONIC_API_KEY (diutamakan), SUBSONIC_USER +
// SUBSONIC_PASSWORD (auth token+salt md5), SUBSONIC_CLIENT, SUBSONIC_VERSION,
// SUBSONIC_TIMEOUT.
//
// Hasil search memakai streamURL/artworkURL proxy lokal addon
// (/subsonic/stream/{id}, /subsonic/cover/{id}), BUKAN URL upstream yang
// mengandung apiKey/token. Proxy tidak meneruskan Authorization/Cookie
// client ke upstream dan tidak meneruskan Set-Cookie/Location upstream ke
// client; redirect upstream diikuti di sisi server saja. Pesan error tidak
// memuat URL upstream maupun kredensial.
// ---------------------------------------------------------------------------

const (
	subProxyStreamPrefix = "/subsonic/stream/"
	subProxyCoverPrefix  = "/subsonic/cover/"
	subChunkSize         = 16 * 1024 // hemat RAM proxy stream
)

var subIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\-]{0,255}$`)

// Header respons upstream yang aman diteruskan ke client.
var subSafeResponseHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range",
	"Accept-Ranges", "Last-Modified", "ETag",
}

func subValidID(value string) bool {
	return subIDRe.MatchString(value) && !strings.Contains(value, "..")
}

type subConfig struct {
	baseURL  string
	apiKey   string
	username string
	password string
	client   string
	version  string
	timeout  time.Duration
}

func subLoadConfig() subConfig {
	timeout := 30.0
	if v := strings.TrimSpace(os.Getenv("SUBSONIC_TIMEOUT")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			timeout = f
		}
	}
	client := strings.TrimSpace(os.Getenv("SUBSONIC_CLIENT"))
	if client == "" {
		client = "stash-flac-addon"
	}
	version := strings.TrimSpace(os.Getenv("SUBSONIC_VERSION"))
	if version == "" {
		version = "1.16.1"
	}
	return subConfig{
		baseURL:  strings.TrimSpace(os.Getenv("SUBSONIC_URL")),
		apiKey:   strings.TrimSpace(os.Getenv("SUBSONIC_API_KEY")),
		username: strings.TrimSpace(os.Getenv("SUBSONIC_USER")),
		password: os.Getenv("SUBSONIC_PASSWORD"),
		client:   client,
		version:  version,
		timeout:  time.Duration(timeout * float64(time.Second)),
	}
}

func (c subConfig) normalizedBase() string {
	base := strings.TrimRight(c.baseURL, "/")
	return strings.TrimSuffix(base, "/rest")
}

func (c subConfig) configured() bool {
	parsed, err := url.Parse(c.normalizedBase())
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" {
		return false
	}
	if parsed.User != nil {
		return false // kredensial tidak boleh menempel di URL
	}
	return c.apiKey != "" || (c.username != "" && c.password != "")
}

// authParams: apiKey bila ada, selain itu token+salt md5(password+salt)
// dengan salt acak per request; password mentah tidak pernah dikirim.
func (c subConfig) authParams() (url.Values, error) {
	params := url.Values{
		"v": {c.version},
		"c": {c.client},
		"f": {"json"},
	}
	if c.apiKey != "" {
		params.Set("apiKey", c.apiKey)
		return params, nil
	}
	saltBytes := make([]byte, 8)
	if _, err := rand.Read(saltBytes); err != nil {
		return nil, err
	}
	salt := hex.EncodeToString(saltBytes)
	sum := md5.Sum([]byte(c.password + salt))
	params.Set("u", c.username)
	params.Set("s", salt)
	params.Set("t", hex.EncodeToString(sum[:]))
	return params, nil
}

func (c subConfig) endpointURL(endpoint string, extra url.Values) (string, error) {
	params, err := c.authParams()
	if err != nil {
		return "", err
	}
	for k, vs := range extra {
		params[k] = vs
	}
	return c.normalizedBase() + "/rest/" + endpoint + "?" + params.Encode(), nil
}

// httpClient: untuk search timeout total berlaku; untuk proxy stream TIDAK
// ada timeout total (akan memutus lagu panjang), hanya dial/TLS/header.
func (c subConfig) httpClient(streaming bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: c.timeout}).DialContext
	transport.TLSHandshakeTimeout = c.timeout
	transport.ResponseHeaderTimeout = c.timeout
	client := &http.Client{Transport: transport}
	if !streaming {
		client.Timeout = c.timeout
	}
	return client
}

// subLocalURL: path proxy lokal, diprefix baseURL addon bila terisi agar
// client menerima URL absolut yang bisa langsung dibuka.
func subLocalURL(prefix, id string) string {
	path := prefix + url.PathEscape(id)
	if base := strings.TrimRight(strings.TrimSpace(baseURL), "/"); base != "" {
		return base + path
	}
	return path
}

// searchSubsonic mencari lagu FLAC di library user via search3.
// Belum dikonfigurasi / upstream gagal -> slice kosong (fail-soft).
func searchSubsonic(q string, limit int) []Track {
	tracks := []Track{}
	cfg := subLoadConfig()
	q = strings.TrimSpace(q)
	if !cfg.configured() || q == "" {
		return tracks
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	// Minta lebih banyak dari limit: hasil non-FLAC dibuang di sini.
	songCount := limit * 5
	if songCount > 500 {
		songCount = 500
	}
	u, err := cfg.endpointURL("search3", url.Values{
		"query":       {q},
		"artistCount": {"0"},
		"albumCount":  {"0"},
		"songCount":   {strconv.Itoa(songCount)},
	})
	if err != nil {
		return tracks
	}
	// Sengaja tidak lewat getJSON: URL mengandung auth dan salt acak,
	// tidak boleh masuk cache/log URL bersama.
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return tracks
	}
	req.Header.Set("User-Agent", cfg.client+"/1.0")
	req.Header.Set("Accept", "application/json")
	resp, err := cfg.httpClient(false).Do(req)
	if err != nil {
		return tracks
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return tracks
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return tracks
	}
	var decoded any
	if json.Unmarshal(body, &decoded) != nil {
		return tracks
	}
	root := obj(obj(decoded)["subsonic-response"])
	if len(root) == 0 || s(root["status"]) != "ok" {
		return tracks
	}
	songs := arr(obj(root["searchResult3"])["song"])
	if len(songs) == 0 {
		// Sebagian server membalas objek tunggal, bukan array.
		if single := obj(obj(root["searchResult3"])["song"]); len(single) > 0 {
			songs = []any{single}
		}
	}
	for _, raw := range songs {
		if track := subToTrack(obj(raw)); track != nil {
			track["relevanceScore"] = relevance(q,
				map[string]any{"creator": s(track["artist"]), "title": s(track["album"])},
				s(track["title"]), s(track["id"]), false)
			tracks = append(tracks, track)
			if len(tracks) >= limit {
				break
			}
		}
	}
	return tracks
}

func subToTrack(song map[string]any) Track {
	if len(song) == 0 {
		return nil
	}
	// Filter FLAC jujur: suffix adalah ekstensi file original.
	if strings.ToLower(s(song["suffix"])) != "flac" {
		return nil
	}
	songID := s(song["id"])
	if !subValidID(songID) {
		return nil
	}
	track := Track{
		"id":       "subsonic:" + songID,
		"title":    s(song["title"]),
		"artist":   s(song["artist"]),
		"album":    s(song["album"]),
		"duration": song["duration"],
		"format":   "flac",
		"source":   "subsonic",
		// Path proxy lokal — tanpa kredensial, aman ke HP.
		"streamURL": subLocalURL(subProxyStreamPrefix, songID),
	}
	for _, key := range []string{"bitRate", "size", "track", "year", "genre"} {
		if song[key] != nil {
			track[key] = song[key]
		}
	}
	bit, _ := metaNum(song["bitDepth"])
	rate, _ := metaNum(song["samplingRate"])
	if rate == 0 {
		rate, _ = metaNum(song["sampleRate"])
	}
	spec := mergeSpec(specFromNumbers(int(bit), int(rate)), parseFlacSpec(s(song["path"])))
	bitrate, _ := metaNum(song["bitRate"])
	applyFlacSpec(track, spec, int(bitrate))
	if cover := s(song["coverArt"]); subValidID(cover) {
		track["artworkURL"] = subLocalURL(subProxyCoverPrefix, cover)
	}
	return track
}

func subSendError(w http.ResponseWriter, r *http.Request, code int, message string) bool {
	body, _ := json.Marshal(map[string]any{"error": message})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return true
}

// proxySubsonic menangani path proxy lokal addon. kind "stream" ->
// GET /rest/stream?id=..&format=raw (file original persis, tanpa
// transcoding); kind "cover" -> GET /rest/getCoverArt?id=..&size=500.
// Return false bila kind bukan milik provider ini; true bila ditangani
// (termasuk respons error 503/404/502 yang sudah ditulis).
func proxySubsonic(w http.ResponseWriter, r *http.Request, kind, id string) bool {
	var endpoint string
	extra := url.Values{"id": {id}}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "stream":
		endpoint = "stream"
		extra.Set("format", "raw")
	case "cover", "getcoverart":
		endpoint = "getCoverArt"
		extra.Set("size", "500")
	default:
		return false
	}
	cfg := subLoadConfig()
	if !cfg.configured() {
		return subSendError(w, r, http.StatusServiceUnavailable,
			"subsonic belum dikonfigurasi")
	}
	if !subValidID(id) {
		return subSendError(w, r, http.StatusNotFound, "id tidak valid")
	}
	u, err := cfg.endpointURL(endpoint, extra)
	if err != nil {
		return subSendError(w, r, http.StatusBadGateway, "upstream tidak terjangkau")
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u, nil)
	if err != nil {
		return subSendError(w, r, http.StatusBadGateway, "upstream tidak terjangkau")
	}
	req.Header.Set("User-Agent", cfg.client+"/1.0")
	// Hanya Range yang diteruskan (seek audio); Authorization/Cookie
	// client tidak pernah sampai ke upstream.
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := cfg.httpClient(true).Do(req)
	if err != nil {
		return subSendError(w, r, http.StatusBadGateway, "upstream tidak terjangkau")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Pesan error tidak memuat URL upstream maupun kredensial.
		return subSendError(w, r, http.StatusBadGateway,
			fmt.Sprintf("upstream HTTP %d", resp.StatusCode))
	}
	sent := map[string]bool{}
	for _, name := range subSafeResponseHeaders {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
			sent[strings.ToLower(name)] = true
		}
	}
	if !sent["content-type"] {
		if endpoint == "stream" {
			w.Header().Set("Content-Type", "audio/flac")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
	}
	if !sent["accept-ranges"] && endpoint == "stream" {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return true
	}
	// Chunk 16KiB; error tulis = client putus (seek/stop), normal untuk audio.
	_, _ = io.CopyBuffer(w, resp.Body, make([]byte, subChunkSize))
	return true
}
