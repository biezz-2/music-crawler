package main

// Migrasi provider ekstra music-crawler dari Python (providers_cc.py,
// providers_books.py, providers_archive.py, providers_streaming.py).
// Stdlib only. Semua search fail-soft: error upstream / tanpa API key /
// query kosong -> nil, tidak pernah panic ke pemanggil.
// Filter lisensi/restricted fail-closed seperti versi Python; label format
// jujur (MP3/OGG/M4A = lossy, FLAC/WAV = lossless, link-out disebut link-out).
//
// Helper dari main.go yang diasumsikan:
//   type Track map[string]any
//   func getJSON(url string, ttl time.Duration) (any, error) // cache LRU
//   func getBytes(url string, ttl time.Duration, headers map[string]string) ([]byte, error)
//   func s(v any) string
//   func arr(v any) []any
//   func obj(v any) map[string]any
//   func clampLimit(n, def, max int) int

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// TTL cache mengikuti Python: books/archive 1 jam, streaming 10 menit.
const (
	pxTTLHour    = time.Hour
	pxTTLStream  = 10 * time.Minute
	pxTTLAudius  = 10 * time.Minute
	pxTTLCC      = time.Hour
	pxAudiusBase = "https://api.audius.co"
	pxLibriVox   = "https://librivox.org/api/feed"
	pxIA         = "https://archive.org"
)

// ---------------------------------------------------------------------------
// Helper lokal (prefix px agar tidak bentrok dengan main.go)
// ---------------------------------------------------------------------------

// pxStr mengubah nilai JSON apa pun jadi string bersih. Untuk string murni
// memakai s() dari main.go; angka JSON (float64) diformat tanpa ".0" agar
// id numerik tetap utuh; list digabung ", " seperti _s() di Python.
func pxStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(s(t))
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(t), 'f', -1, 32)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case json.Number:
		return t.String()
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			if p := pxStr(e); p != "" {
				parts = append(parts, p)
			}
		}
		return strings.Join(parts, ", ")
	default:
		return strings.TrimSpace(s(v))
	}
}

// pxStrList menormalkan field yang bisa string tunggal atau list string.
func pxStrList(v any) []string {
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) == "" {
			return nil
		}
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if p := pxStr(e); p != "" {
				out = append(out, p)
			}
		}
		return out
	case nil:
		return nil
	default:
		if p := pxStr(v); p != "" {
			return []string{p}
		}
		return nil
	}
}

func pxFirst(v any) string {
	if l := pxStrList(v); len(l) > 0 {
		return l[0]
	}
	return ""
}

func pxJoin(v any, sep string) string {
	return strings.Join(pxStrList(v), sep)
}

// pxBool meniru _truthy Python: true/"true"/"1"/"yes" (case-insensitive).
func pxBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes":
			return true
		}
		return false
	case float64:
		return t != 0
	default:
		return false
	}
}

func pxInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case float32:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case json.Number:
		f, _ := t.Float64()
		return int(f)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return int(f)
	default:
		return 0
	}
}

// pxDuration: detik dari angka, "mm:ss"/"hh:mm:ss", atau string angka.
// Mengembalikan int detik, atau nil bila tidak diketahui (seperti Python None).
func pxDuration(v any) any {
	if v == nil {
		return nil
	}
	if str, ok := v.(string); ok {
		str = strings.TrimSpace(str)
		if str == "" {
			return nil
		}
		parts := strings.Split(str, ":")
		total := 0.0
		for _, p := range parts {
			f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
			if err != nil {
				return nil
			}
			total = total*60 + f
		}
		return int(total)
	}
	switch v.(type) {
	case float64, float32, int, int64, json.Number:
		return pxInt(v)
	}
	return nil
}

var pxAudioExts = []string{".mp3", ".ogg", ".oga", ".wav", ".flac", ".m4a"}

// pxAudioFmt mengembalikan ekstensi audio dari path URL, "" bila bukan
// file audio langsung (meniru _fmt providers_archive.py).
func pxAudioFmt(raw string) string {
	path := raw
	if u, err := url.Parse(raw); err == nil && u.Path != "" {
		path = u.Path
	} else if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	path = strings.ToLower(path)
	for _, ext := range pxAudioExts {
		if strings.HasSuffix(path, ext) {
			return ext[1:]
		}
	}
	return ""
}

// pxQuality label jujur: FLAC/WAV lossless, sisanya lossy.
func pxQuality(format string) string {
	switch format {
	case "flac":
		return "FLAC"
	case "wav":
		return "WAV"
	default:
		return strings.ToUpper(format) + " (lossy)"
	}
}

func pxTrunc(str string, maxRunes int) string {
	r := []rune(str)
	if len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return str
}

// pxEscapePath meng-escape tiap segmen path (slash pemisah dipertahankan,
// seperti urllib.parse.quote default di Python).
func pxEscapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

func pxEnv(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

// pxArchiveTrack meniru _track providers_archive.py: tanpa format audio
// langsung atau tanpa judul -> nil. Ditambah field provider.
func pxArchiveTrack(id, title, artist, album, stream, license, licenseURL, source, artwork, provider string) Track {
	format := pxAudioFmt(stream)
	if format == "" || strings.TrimSpace(title) == "" {
		return nil
	}
	if strings.TrimSpace(artist) == "" {
		artist = album
	}
	return Track{
		"id":           id,
		"title":        pxTrunc(title, 200),
		"artist":       pxTrunc(artist, 160),
		"album":        album,
		"duration":     nil,
		"format":       format,
		"audioQuality": pxQuality(format),
		"artworkURL":   artwork,
		"streamURL":    stream,
		"license":      license,
		"licenseURL":   licenseURL,
		"sourceURL":    source,
		"provider":     provider,
	}
}

// ---------------------------------------------------------------------------
// ccMixter (providers_cc.py)
// ---------------------------------------------------------------------------

var pxCCLicensePrefixes = []string{
	"https://creativecommons.org/licenses/",
	"http://creativecommons.org/licenses/",
	"https://creativecommons.org/publicdomain/",
	"http://creativecommons.org/publicdomain/",
}

func searchCCMixter(q string, limit int) []Track {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	limit = clampLimit(limit, 20, 20)
	u := "https://ccmixter.org/api/query?" + url.Values{
		"f":      {"json"},
		"limit":  {strconv.Itoa(limit)},
		"search": {q},
	}.Encode()
	data, err := getJSON(u, pxTTLCC)
	if err != nil {
		return nil
	}
	var out []Track
	for _, item := range arr(data) {
		up := obj(item)
		if up == nil {
			continue
		}
		licURL := pxStr(up["license_url"])
		ok := false
		for _, p := range pxCCLicensePrefixes {
			if strings.HasPrefix(licURL, p) {
				ok = true
				break
			}
		}
		if !ok {
			continue // lisensi tak dikenal/bukan CC: fail closed
		}
		var files []map[string]any
		for _, fi := range arr(up["files"]) {
			f := obj(fi)
			if f == nil {
				continue
			}
			info := obj(f["file_format_info"])
			if pxStr(info["media-type"]) == "audio" && pxStr(f["download_url"]) != "" {
				files = append(files, f)
			}
		}
		if len(files) == 0 {
			continue
		}
		// Utamakan mp3/ogg untuk /non-flac; flac tunggal dilabeli jujur.
		sort.SliceStable(files, func(i, j int) bool {
			pi := 1
			if n := strings.ToLower(pxStr(files[i]["file_name"])); strings.HasSuffix(n, ".mp3") || strings.HasSuffix(n, ".ogg") {
				pi = 0
			}
			pj := 1
			if n := strings.ToLower(pxStr(files[j]["file_name"])); strings.HasSuffix(n, ".mp3") || strings.HasSuffix(n, ".ogg") {
				pj = 0
			}
			return pi < pj
		})
		f := files[0]
		name := pxStr(f["file_name"])
		ext := ""
		if i := strings.LastIndex(name, "."); i >= 0 {
			ext = strings.ToLower(name[i+1:])
		}
		format := ext
		if format == "" {
			format = "mp3"
		}
		artist := pxStr(up["user_real_name"])
		if artist == "" {
			artist = pxStr(up["user_name"])
		}
		title := pxStr(up["upload_name"])
		if title == "" {
			title = "Untitled"
		}
		dur := pxDuration(obj(f["file_format_info"])["ps"])
		if dur == nil {
			dur = 0
		}
		out = append(out, Track{
			"id":           "ccmixter:" + pxStr(up["upload_id"]),
			"title":        title,
			"artist":       artist,
			"album":        "ccMixter",
			"duration":     dur,
			"format":       format,
			"audioQuality": pxQuality(format),
			"artworkURL":   "",
			"streamURL":    pxStr(f["download_url"]),
			"license":      pxStr(up["license_name"]),
			"licenseURL":   licURL,
			"sourceURL":    pxStr(up["file_page_url"]),
			"provider":     "ccmixter",
			"downloadable": true,
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Audius (providers_cc.py)
// ---------------------------------------------------------------------------

func searchAudius(q string, limit int) []Track {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	limit = clampLimit(limit, 20, 20)
	u := pxAudiusBase + "/v1/tracks/search?" + url.Values{
		"query":    {q},
		"app_name": {"music-crawler"},
	}.Encode()
	data, err := getJSON(u, pxTTLAudius)
	if err != nil {
		return nil
	}
	var out []Track
	for _, item := range arr(obj(data)["data"]) {
		t := obj(item)
		if t == nil || pxBool(t["is_delete"]) || pxBool(t["is_unlisted"]) || pxStr(t["id"]) == "" {
			continue
		}
		id := pxStr(t["id"])
		lic := pxStr(t["license"])
		licLower := strings.ToLower(lic)
		isCC := strings.Contains(licLower, "creative") || strings.HasPrefix(licLower, "cc")
		user := obj(t["user"])
		cover := obj(t["cover_art"])
		artwork := pxStr(cover["480x480"])
		if artwork == "" {
			artwork = pxStr(cover["150x150"])
		}
		album := pxStr(obj(t["album_backlink"])["playlist_name"])
		if album == "" {
			album = "Audius"
		}
		artist := pxStr(user["name"])
		if artist == "" {
			artist = pxStr(user["handle"])
		}
		title := pxStr(t["title"])
		if title == "" {
			title = "Untitled"
		}
		license := lic
		if license == "" {
			license = "All Rights Reserved"
		}
		permalink := pxStr(user["permalink"])
		if permalink != "" && !strings.HasPrefix(permalink, "/") {
			permalink = "/" + permalink
		}
		slug := pxStr(t["slug"])
		if slug == "" {
			slug = id
		}
		out = append(out, Track{
			"id":           "audius:" + id,
			"title":        title,
			"artist":       artist,
			"album":        album,
			"duration":     pxInt(t["duration"]),
			"format":       "mp3",
			"audioQuality": "MP3 320 (lossy)",
			"artworkURL":   artwork,
			"streamURL":    pxAudiusBase + "/v1/tracks/" + url.PathEscape(id) + "/stream?app_name=music-crawler",
			"license":      license,
			"licenseURL":   "",
			"sourceURL":    "https://audius.co" + permalink + "/" + slug,
			"provider":     "audius",
			// Download hanya bila artis mengaktifkan DAN lisensi CC.
			"downloadable": pxBool(t["is_downloadable"]) && isCC,
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// LibriVox (providers_books.py)
// ---------------------------------------------------------------------------

// pxLibriVoxBooks: prefix judul dulu (^), lalu penulis, lalu judul biasa.
// Maks 3 buku, tanpa extended=1 agar respons kecil.
func pxLibriVoxBooks(q string) []any {
	for _, params := range []url.Values{
		{"title": {"^" + q}},
		{"author": {q}},
		{"title": {q}},
	} {
		params.Set("format", "json")
		params.Set("coverart", "1")
		params.Set("limit", "3")
		data, err := getJSON(pxLibriVox+"/audiobooks/?"+params.Encode(), pxTTLHour)
		if err != nil {
			continue
		}
		if books := arr(obj(data)["books"]); len(books) > 0 {
			if len(books) > 3 {
				books = books[:3]
			}
			return books
		}
	}
	return nil
}

func pxIsDigits(str string) bool {
	if str == "" {
		return false
	}
	for _, r := range str {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func pxIsMP3(raw string) bool {
	path := strings.SplitN(raw, "?", 2)[0]
	return strings.HasSuffix(strings.ToLower(path), ".mp3")
}

func searchLibriVox(q string, limit int) []Track {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	limit = clampLimit(limit, 20, 50)
	var out []Track
	for _, bi := range pxLibriVoxBooks(q) {
		if len(out) >= limit {
			break
		}
		book := obj(bi)
		if book == nil {
			continue
		}
		pid := pxStr(book["id"])
		if !pxIsDigits(pid) {
			continue
		}
		var authorNames []string
		for _, ai := range arr(book["authors"]) {
			a := obj(ai)
			name := strings.TrimSpace(pxStr(a["first_name"]) + " " + pxStr(a["last_name"]))
			if name != "" {
				authorNames = append(authorNames, name)
			}
		}
		authors := strings.Join(authorNames, ", ")
		if authors == "" {
			authors = "LibriVox"
		}
		u := pxLibriVox + "/audiotracks?" + url.Values{
			"project_id": {pid},
			"format":     {"json"},
		}.Encode()
		data, err := getJSON(u, pxTTLHour)
		if err != nil {
			continue
		}
		artwork := pxStr(book["coverart_thumbnail"])
		if artwork == "" {
			artwork = pxStr(book["coverart_jpg"])
		}
		source := pxStr(book["url_librivox"])
		if source == "" {
			source = "https://librivox.org/"
		}
		for _, si := range arr(obj(data)["sections"]) {
			if len(out) >= limit {
				break
			}
			sec := obj(si)
			if sec == nil {
				continue
			}
			stream := pxStr(sec["listen_url"])
			if !pxIsMP3(stream) {
				continue
			}
			var readerNames []string
			for _, ri := range arr(sec["readers"]) {
				if n := pxStr(obj(ri)["display_name"]); n != "" {
					readerNames = append(readerNames, n)
				}
			}
			artist := authors
			if len(readerNames) > 0 {
				artist += " (dibaca " + strings.Join(readerNames, ", ") + ")"
			}
			title := pxStr(sec["title"])
			if title == "" {
				title = pxStr(book["title"])
			}
			out = append(out, Track{
				"id":           "librivox:" + pid + "/" + pxStr(sec["id"]),
				"title":        title,
				"artist":       artist,
				"album":        pxStr(book["title"]),
				"duration":     pxDuration(sec["playtime"]),
				"format":       "mp3",
				"audioQuality": "MP3 (lossy)",
				"artworkURL":   artwork,
				"streamURL":    stream,
				"license":      "Public Domain (LibriVox)",
				"licenseURL":   "https://librivox.org/pages/public-domain/",
				"sourceURL":    source,
				"collection":   "librivox",
				"category":     "audiobook",
				"provider":     "librivox",
			})
		}
	}
	return out
}

// resolveLibriVox meniru cabang librivox: dari resolve_stream Python.
// id "librivox:{project_id}/{section_id}" -> dict stream Mornye atau nil.
func resolveLibriVox(id string) map[string]any {
	id = strings.TrimSpace(id)
	rest, ok := strings.CutPrefix(id, "librivox:")
	if !ok {
		return nil
	}
	pid, sid, found := strings.Cut(rest, "/")
	if !found || !pxIsDigits(pid) || !pxIsDigits(sid) {
		return nil
	}
	u := pxLibriVox + "/audiotracks?" + url.Values{
		"project_id": {pid},
		"format":     {"json"},
	}.Encode()
	data, err := getJSON(u, pxTTLHour)
	if err != nil {
		return nil
	}
	for _, si := range arr(obj(data)["sections"]) {
		sec := obj(si)
		if sec == nil || pxStr(sec["id"]) != sid {
			continue
		}
		stream := pxStr(sec["listen_url"])
		if !pxIsMP3(stream) {
			return nil
		}
		return map[string]any{
			"url":       stream,
			"format":    "mp3",
			"codec":     "mp3",
			"container": "mp3",
			"manifest":  "none",
			"encrypted": false,
			"quality":   "MP3 (lossy) (LibriVox)",
			"license":   "Public Domain (LibriVox)",
			"sourceURL": "https://librivox.org/",
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Internet Archive: audiobook/puisi + old time radio (providers_books.py)
// ---------------------------------------------------------------------------

var pxIACollections = []string{"librivoxaudio", "audio_bookspoetry", "oldtimeradio"}

var pxIACategory = map[string]string{
	"librivoxaudio":     "audiobook",
	"audio_bookspoetry": "audiobook",
	"oldtimeradio":      "radio",
}

var pxRestrictedCollections = map[string]bool{
	"lending": true, "inlibrary": true, "printdisabled": true, "lendingebooks": true,
}

// pxIARestricted: fail-closed untuk access-restricted-item / is_dark /
// koleksi lending, dicek di dokumen search dan metadata item.
func pxIARestricted(srcs ...map[string]any) bool {
	for _, src := range srcs {
		if src == nil {
			continue
		}
		if pxBool(src["access-restricted-item"]) || pxBool(src["is_dark"]) {
			return true
		}
		for _, c := range pxStrList(src["collection"]) {
			if pxRestrictedCollections[strings.ToLower(c)] {
				return true
			}
		}
	}
	return false
}

var (
	pxIATermClean = regexp.MustCompile(`[^\p{L}\p{N}_\- ]`)
	pxIANameClean = regexp.MustCompile(`[-_]+`)
)

func searchIABooks(q string, limit int) []Track {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	limit = clampLimit(limit, 20, 50)
	cols := pxIACollections
	var terms []string
	for _, w := range strings.Fields(q) {
		if t := strings.TrimSpace(pxIATermClean.ReplaceAllString(w, " ")); t != "" {
			terms = append(terms, t)
		}
	}
	colParts := make([]string, len(cols))
	for i, c := range cols {
		colParts[i] = "collection:" + c
	}
	parts := []string{
		"mediatype:audio",
		"(" + strings.Join(colParts, " OR ") + ")",
		`format:"MP3"`,
	}
	for _, t := range terms {
		parts = append(parts, "(title:("+t+") OR creator:("+t+"))")
	}
	rows := limit
	if rows < 6 {
		rows = 6
	}
	if rows > 12 {
		rows = 12
	}
	params := url.Values{
		"q":      {strings.Join(parts, " AND ")},
		"fl[]":   {"identifier", "title", "creator", "collection", "licenseurl", "rights", "access-restricted-item", "downloads"},
		"rows":   {strconv.Itoa(rows)},
		"sort[]": {"downloads desc"},
		"output": {"json"},
	}
	data, err := getJSON(pxIA+"/advancedsearch.php?"+params.Encode(), pxTTLHour)
	if err != nil {
		return nil
	}
	docs := arr(obj(obj(data)["response"])["docs"])
	var out []Track
	for _, di := range docs { // sekuensial, berhenti begitu limit tercapai
		if len(out) >= limit {
			break
		}
		doc := obj(di)
		if doc == nil {
			continue
		}
		ident := pxStr(doc["identifier"])
		if ident == "" || pxIARestricted(doc) {
			continue
		}
		metaData, err := getJSON(pxIA+"/metadata/"+url.PathEscape(ident), pxTTLHour)
		if err != nil {
			continue
		}
		meta := obj(metaData)
		md := obj(meta["metadata"])
		if pxIARestricted(doc, md) {
			continue
		}
		docCols := pxStrList(doc["collection"])
		if len(docCols) == 0 {
			docCols = pxStrList(md["collection"])
		}
		hit := cols[0]
		for _, c := range cols {
			found := false
			for _, dc := range docCols {
				if dc == c {
					found = true
					break
				}
			}
			if found {
				hit = c
				break
			}
		}
		licenseURL := pxStr(doc["licenseurl"])
		if licenseURL == "" {
			licenseURL = pxStr(md["licenseurl"])
		}
		artist := pxStr(doc["creator"])
		if artist == "" {
			artist = pxStr(md["creator"])
		}
		album := pxStr(doc["title"])
		if album == "" {
			album = pxStr(md["title"])
		}
		license := pxStr(doc["rights"])
		if license == "" {
			license = pxStr(md["rights"])
		}
		perItem := 0
		for _, fi := range arr(meta["files"]) {
			if len(out) >= limit || perItem >= 5 {
				break
			}
			f := obj(fi)
			if f == nil {
				continue
			}
			name := pxStr(f["name"])
			if !strings.HasSuffix(strings.ToLower(name), ".mp3") || strings.Contains(name, "..") {
				continue
			}
			perItem++
			title := pxStr(f["title"])
			if title == "" {
				base := name[:len(name)-len(".mp3")]
				title = strings.TrimSpace(pxIANameClean.ReplaceAllString(base, " "))
			}
			out = append(out, Track{
				"id":           ident + "/" + name,
				"title":        title,
				"artist":       artist,
				"album":        album,
				"duration":     pxDuration(f["length"]),
				"format":       "mp3",
				"audioQuality": "MP3 (lossy)",
				"artworkURL":   pxIA + "/services/img/" + url.PathEscape(ident),
				"streamURL":    pxIA + "/download/" + url.PathEscape(ident) + "/" + pxEscapePath(name),
				"license":      license,
				"licenseURL":   licenseURL,
				"sourceURL":    pxIA + "/details/" + url.PathEscape(ident),
				"collection":   hit,
				"category":     pxIACategory[hit],
				"provider":     "internet-archive",
			})
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// LOC National Jukebox (providers_archive.py)
// ---------------------------------------------------------------------------

// pxTitleCase meniru str.title() Python secukupnya untuk nama kontributor.
func pxTitleCase(str string) string {
	r := []rune(strings.ToLower(str))
	wordStart := true
	for i, c := range r {
		if unicode.IsLetter(c) || unicode.IsDigit(c) {
			if wordStart {
				r[i] = unicode.ToUpper(c)
			}
			wordStart = false
		} else {
			wordStart = true
		}
	}
	return string(r)
}

func searchLOC(q string, limit int) []Track {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	limit = clampLimit(limit, 20, 20)
	u := "https://www.loc.gov/collections/national-jukebox/?" + url.Values{
		"q":     {q},
		"fo":    {"json"},
		"c":     {strconv.Itoa(limit)},
		"dates": {"1900/1922"},
	}.Encode()
	data, err := getJSON(u, pxTTLHour)
	if err != nil {
		return nil
	}
	var out []Track
	for _, ri := range arr(obj(data)["results"]) {
		r := obj(ri)
		if r == nil || pxBool(r["access_restricted"]) {
			continue
		}
		dateStr := pxStr(r["date"])
		if len(dateStr) > 4 {
			dateStr = dateStr[:4]
		}
		year, err := strconv.Atoi(dateStr)
		if err != nil || year >= 1923 {
			continue // gerbang public domain AS: hanya terbit <1923
		}
		stream := ""
		for _, xi := range arr(r["resources"]) {
			if m := pxStr(obj(xi)["media"]); m != "" {
				stream = m
				break
			}
		}
		if stream == "" {
			continue
		}
		item := obj(r["item"])
		// rights_advisory Jukebox umumnya courtesy sumber transfer, bukan
		// larangan; gerbang haknya tahun <1923. Advisory ditampilkan apa adanya.
		advisory := pxStr(item["rights_advisory"])
		if advisory == "" {
			advisory = pxStr(r["rights_advisory"])
		}
		artist := pxJoin(r["contributor_primary"], ", ")
		if artist == "" {
			artist = pxJoin(r["contributor"], ", ")
		}
		artwork := ""
		if img := pxFirst(r["image_url"]); img != "" {
			artwork = strings.SplitN(img, "#", 2)[0]
		}
		license := "Public domain (AS, terbit <1923)"
		if advisory != "" {
			license += "; " + advisory
		}
		rawID := strings.TrimRight(pxStr(r["id"]), "/")
		if i := strings.LastIndex(rawID, "/"); i >= 0 {
			rawID = rawID[i+1:]
		}
		if t := pxArchiveTrack("loc:"+rawID, pxStr(r["title"]), pxTitleCase(artist),
			"LOC National Jukebox", stream, license, "", pxStr(r["url"]), artwork, "loc"); t != nil {
			out = append(out, t)
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Europeana (providers_archive.py) + British Library (providers_streaming.py)
// ---------------------------------------------------------------------------

// pxRightsAllowed: PD/CC0/CC BY/CC BY-SA saja; NC/ND ditolak (fail-closed).
func pxRightsAllowed(rights []string) bool {
	joined := strings.ToLower(strings.Join(rights, " "))
	if joined == "" || strings.Contains(joined, "-nc") || strings.Contains(joined, "-nd") {
		return false
	}
	for _, k := range []string{"publicdomain", "public domain", "cc0", "licenses/by/", "licenses/by-sa/"} {
		if strings.Contains(joined, k) {
			return true
		}
	}
	return false
}

func searchEuropeana(q string, limit int) []Track {
	key := pxEnv("EUROPEANA_API_KEY")
	q = strings.TrimSpace(q)
	if key == "" || q == "" {
		return nil // tanpa key provider nonaktif, bukan error
	}
	limit = clampLimit(limit, 20, 20)
	u := "https://api.europeana.eu/record/v2/search.json?" + url.Values{
		"wskey": {key},
		"query": {q},
		"rows":  {strconv.Itoa(limit)},
		"qf":    {"TYPE:SOUND", "reusability=open"},
		"media": {"true"},
	}.Encode()
	data, err := getJSON(u, pxTTLHour)
	if err != nil {
		return nil
	}
	var out []Track
	for _, ii := range arr(obj(data)["items"]) {
		it := obj(ii)
		if it == nil {
			continue
		}
		rights := pxStrList(it["rights"])
		if !pxRightsAllowed(rights) {
			continue
		}
		stream := ""
		for _, cand := range pxStrList(it["edmIsShownBy"]) {
			if pxAudioFmt(cand) != "" {
				stream = cand
				break
			}
		}
		if stream == "" {
			continue // hanya file audio langsung, jangan tebak pola URL
		}
		if t := pxArchiveTrack(
			"europeana:"+strings.Trim(pxStr(it["id"]), "/"),
			pxFirst(it["title"]),
			pxJoin(it["dcCreator"], ", "),
			"Europeana", stream, rights[0], rights[0],
			pxFirst(it["edmIsShownAt"]), pxFirst(it["edmPreview"]),
			"europeana"); t != nil {
			out = append(out, t)
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// searchBritishLibrary: subset terbuka British Library via Europeana.
// Filter hak memakai pxRightsAllowed (lebih ketat dari Python streaming
// yang hanya cek substring "by/" sehingga BY-NC ikut lolos; di sini NC/ND
// tetap ditolak). Format asal tidak ditebak: "audio" + label cek asal,
// kecuali ekstensi stream jelas maka format/label mengikuti ekstensi.
func searchBritishLibrary(q string, limit int) []Track {
	key := pxEnv("EUROPEANA_API_KEY")
	q = strings.TrimSpace(q)
	if key == "" || q == "" {
		return nil
	}
	limit = clampLimit(limit, 10, 20)
	u := "https://api.europeana.eu/record/v2/search.json?" + url.Values{
		"wskey":       {key},
		"query":       {q},
		"rows":        {strconv.Itoa(limit)},
		"media":       {"true"},
		"qf":          {"TYPE:SOUND", `DATA_PROVIDER:"British Library"`},
		"reusability": {"open"},
	}.Encode()
	data, err := getJSON(u, pxTTLStream)
	if err != nil {
		return nil
	}
	var out []Track
	for _, ii := range arr(obj(data)["items"]) {
		if len(out) >= limit {
			break
		}
		it := obj(ii)
		if it == nil {
			continue
		}
		rights := pxStrList(it["rights"])
		if !pxRightsAllowed(rights) {
			continue
		}
		title := pxFirst(it["title"])
		artist := pxFirst(it["dcCreator"])
		if artist == "" {
			artist = "British Library"
		}
		stream := pxFirst(it["edmIsShownBy"])
		format := pxAudioFmt(stream)
		quality := ""
		if format != "" {
			quality = pxQuality(format) + " (British Library via Europeana)"
		} else {
			format = "audio"
			quality = "Subset terbuka Europeana — cek format asal"
		}
		id := pxStr(it["id"])
		if id == "" {
			id = title
		}
		out = append(out, Track{
			"id":           "europeana-bl:" + id,
			"title":        title,
			"artist":       artist,
			"album":        "British Library via Europeana",
			"duration":     nil,
			"format":       format,
			"audioQuality": quality,
			"artworkURL":   pxFirst(it["edmPreview"]),
			"streamURL":    stream,
			"license":      strings.Join(rights, " "),
			"licenseURL":   rights[0],
			"sourceURL":    pxStr(it["guid"]),
			"downloadable": false,
			"linkOut":      false,
			"provider":     "europeana-british-library",
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Gallica SRU (providers_archive.py)
// ---------------------------------------------------------------------------

// pxGallicaRecords mem-parse XML SRU secara namespace-agnostic: untuk tiap
// elemen recordData, kumpulkan teks elemen Dublin Core di dalamnya
// (title/creator/rights/identifier/relation/...) per nama lokal.
func pxGallicaRecords(body []byte) []map[string][]string {
	dec := xml.NewDecoder(strings.NewReader(string(body)))
	dec.Strict = false
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil // perlakukan apa adanya; Gallica umumnya UTF-8
	}
	var records []map[string][]string
	var cur map[string][]string
	depth := 0       // kedalaman di dalam recordData; 0 = di luar
	var field string // nama elemen DC yang sedang dibaca
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			break // EOF / XML rusak: kembalikan yang sudah terkumpul
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				if t.Name.Local == "recordData" {
					cur = map[string][]string{}
					depth = 1
					field = ""
				}
				continue
			}
			depth++
			field = t.Name.Local
			text.Reset()
		case xml.CharData:
			if depth > 0 && field != "" {
				text.Write([]byte(t))
			}
		case xml.EndElement:
			if depth == 0 {
				continue
			}
			if depth == 1 && t.Name.Local == "recordData" {
				records = append(records, cur)
				cur = nil
				depth = 0
				field = ""
				continue
			}
			if field == t.Name.Local {
				if v := strings.TrimSpace(text.String()); v != "" && cur != nil {
					cur[field] = append(cur[field], v)
				}
				field = ""
				text.Reset()
			}
			depth--
		}
	}
	return records
}

func searchGallica(q string, limit int) []Track {
	q = strings.TrimSpace(strings.NewReplacer(`"`, " ", `\`, " ").Replace(q))
	if q == "" {
		return nil
	}
	limit = clampLimit(limit, 20, 20)
	cql := `(dc.title all "` + q + `") and (dc.type all "audio")`
	u := "https://gallica.bnf.fr/SRU?" + url.Values{
		"version":        {"1.2"},
		"operation":      {"searchRetrieve"},
		"query":          {cql},
		"maximumRecords": {strconv.Itoa(limit)},
		"recordSchema":   {"dublincore"},
	}.Encode()
	body, err := getBytes(u, pxTTLHour, map[string]string{"Accept": "application/xml"})
	if err != nil {
		return nil
	}
	var out []Track
	for _, rec := range pxGallicaRecords(body) {
		rights := strings.ToLower(strings.Join(rec["rights"], " "))
		if !strings.Contains(rights, "domaine public") {
			continue // fail-closed: gratis diakses != public domain
		}
		urls := append(append([]string{}, rec["identifier"]...), rec["relation"]...)
		stream, ark := "", ""
		for _, cand := range urls {
			if stream == "" && strings.HasPrefix(cand, "http") && pxAudioFmt(cand) != "" {
				stream = cand
			}
			if ark == "" && strings.Contains(cand, "ark:/12148/") {
				ark = cand
			}
		}
		if stream == "" {
			continue // tanpa URL audio langsung di metadata, jangan tebak pola
		}
		title := ""
		if len(rec["title"]) > 0 {
			title = rec["title"][0]
		}
		idPart := pxTrunc(title, 60)
		if ark != "" {
			idPart = ark[strings.LastIndex(ark, "/")+1:]
		}
		if t := pxArchiveTrack("gallica:"+idPart, title,
			strings.Join(rec["creator"], ", "), "Gallica (BnF)", stream,
			"Domaine public", "", ark, "", "gallica"); t != nil {
			out = append(out, t)
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Jamendo (providers_streaming.py) — streaming saja, tanpa cache/download
// ---------------------------------------------------------------------------

func searchJamendo(q string, limit int) []Track {
	cid := pxEnv("JAMENDO_CLIENT_ID")
	q = strings.TrimSpace(q)
	if cid == "" || q == "" {
		return nil
	}
	limit = clampLimit(limit, 10, 20)
	u := "https://api.jamendo.com/v3.0/tracks/?" + url.Values{
		"client_id":   {cid},
		"format":      {"json"},
		"search":      {q},
		"limit":       {strconv.Itoa(limit)},
		"audioformat": {"flac"},
		"include":     {"musicinfo"},
	}.Encode()
	data, err := getJSON(u, pxTTLStream)
	if err != nil {
		return nil
	}
	var out []Track
	for _, ti := range arr(obj(data)["results"]) {
		if len(out) >= limit {
			break
		}
		t := obj(ti)
		if t == nil {
			continue
		}
		stream := pxStr(t["audio"]) // stream saja; audiodownload sengaja tidak dipakai
		if stream == "" {
			continue
		}
		isFLAC := strings.Contains(strings.ToLower(stream), ".flac")
		format, quality := "mp3", "MP3 (Jamendo streaming)"
		if isFLAC {
			format, quality = "flac", "FLAC (Jamendo streaming, no offline)"
		}
		album := pxStr(t["album_name"])
		if album == "" {
			album = "Jamendo"
		}
		artwork := pxStr(t["album_image"])
		if artwork == "" {
			artwork = pxStr(t["image"])
		}
		out = append(out, Track{
			"id":           "jamendo:" + pxStr(t["id"]),
			"title":        pxStr(t["name"]),
			"artist":       pxStr(t["artist_name"]),
			"album":        album,
			"duration":     pxDuration(t["duration"]),
			"format":       format,
			"audioQuality": quality,
			"artworkURL":   artwork,
			"streamURL":    stream,
			"license":      pxStr(t["license_ccurl"]),
			"licenseURL":   pxStr(t["license_ccurl"]),
			"sourceURL":    pxStr(t["shareurl"]),
			"downloadable": false,
			"linkOut":      false,
			"provider":     "jamendo",
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Podcast Index (providers_streaming.py) — lookup metadata saja
// ---------------------------------------------------------------------------

func searchPodcastIndex(q string, limit int) []Track {
	key := pxEnv("PODCASTINDEX_API_KEY")
	secret := pxEnv("PODCASTINDEX_API_SECRET")
	q = strings.TrimSpace(q)
	if key == "" || secret == "" || q == "" {
		return nil
	}
	limit = clampLimit(limit, 10, 20)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sum := sha1.Sum([]byte(key + secret + ts))
	auth := hex.EncodeToString(sum[:])
	u := "https://api.podcastindex.org/api/1.0/search/byterm?" + url.Values{
		"q":   {q},
		"max": {strconv.Itoa(limit)},
	}.Encode()
	// getJSON tidak membawa header, jadi auth lewat getBytes + unmarshal.
	body, err := getBytes(u, pxTTLStream, map[string]string{
		"X-Auth-Key":    key,
		"X-Auth-Date":   ts,
		"Authorization": auth,
		"Accept":        "application/json",
	})
	if err != nil {
		return nil
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil
	}
	var out []Track
	for _, fi := range arr(obj(data)["feeds"]) {
		if len(out) >= limit {
			break
		}
		f := obj(fi)
		if f == nil {
			continue
		}
		artwork := pxStr(f["artwork"])
		if artwork == "" {
			artwork = pxStr(f["image"])
		}
		source := pxStr(f["link"])
		if source == "" {
			source = pxStr(f["url"])
		}
		out = append(out, Track{
			"id":           "podcastindex:" + pxStr(f["id"]),
			"title":        pxStr(f["title"]),
			"artist":       pxStr(f["author"]),
			"album":        "Podcast (lookup saja)",
			"duration":     nil,
			"format":       "podcast",
			"audioQuality": "Lookup saja — audio di publisher",
			"artworkURL":   artwork,
			"streamURL":    "",
			"license":      "",
			"licenseURL":   "",
			"sourceURL":    source,
			"downloadable": false,
			"linkOut":      true,
			"provider":     "podcastindex",
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Link-out: SoundCloud + Smithsonian (providers_streaming.py)
// ---------------------------------------------------------------------------

// linkOutTracks mengembalikan track link-out resmi saja: pencarian
// SoundCloud (tanpa API/scraping/download) dan Smithsonian (Open Access
// CC0 bila SMITHSONIAN_API_KEY ada dan hasilnya CC0; selain itu link
// pencarian Folkways free downloads). Katalog komersial tidak di-crawl.
func linkOutTracks(q string) []Track {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	scURL := "https://soundcloud.com/search/sounds?" + url.Values{"q": {q}}.Encode()
	out := []Track{{
		"id":           "soundcloud:search:" + q,
		"title":        "Cari di SoundCloud: " + q,
		"artist":       "SoundCloud",
		"album":        "Player link-out",
		"duration":     nil,
		"format":       "link",
		"audioQuality": "Link-out saja — tanpa download",
		"artworkURL":   "",
		"streamURL":    scURL,
		"license":      "",
		"licenseURL":   "",
		"sourceURL":    scURL,
		"downloadable": false,
		"linkOut":      true,
		"provider":     "soundcloud",
	}}
	if rows := pxSmithsonianTracks(q); len(rows) > 0 {
		return append(out, rows...)
	}
	fwURL := "https://folkways.si.edu/search?" + url.Values{"query": {q}}.Encode()
	return append(out, Track{
		"id":           "smithsonian:search:" + q,
		"title":        "Smithsonian Folkways free downloads: " + q,
		"artist":       "Smithsonian Folkways",
		"album":        "Link-out",
		"duration":     nil,
		"format":       "link",
		"audioQuality": "Link-out saja — katalog komersial tidak di-crawl",
		"artworkURL":   "",
		"streamURL":    fwURL,
		"license":      "",
		"licenseURL":   "",
		"sourceURL":    fwURL,
		"downloadable": false,
		"linkOut":      true,
		"provider":     "smithsonian",
	})
}

// pxSmithsonianTracks: Open Access API, hanya baris yang menyatakan CC0
// (cek substring pada JSON content seperti Python). Tanpa key/gagal/kosong
// -> nil, pemanggil jatuh ke link Folkways.
func pxSmithsonianTracks(q string) []Track {
	key := pxEnv("SMITHSONIAN_API_KEY")
	if key == "" {
		return nil
	}
	u := "https://api.si.edu/openaccess/api/v1.0/search?" + url.Values{
		"api_key": {key},
		"q":       {q + " AND online_media_type:Sound"},
		"rows":    {"10"},
	}.Encode()
	data, err := getJSON(u, pxTTLStream)
	if err != nil {
		return nil
	}
	rows := arr(obj(obj(data)["response"])["rows"])
	var out []Track
	for _, ri := range rows {
		if len(out) >= 10 {
			break
		}
		r := obj(ri)
		if r == nil {
			continue
		}
		content := obj(r["content"])
		raw, err := json.Marshal(content)
		if err != nil {
			continue
		}
		if len(raw) > 2000 {
			raw = raw[:2000]
		}
		if !strings.Contains(string(raw), "CC0") {
			continue
		}
		link := pxStr(obj(content["descriptiveNonRepeating"])["record_link"])
		out = append(out, Track{
			"id":           "smithsonian:" + pxStr(r["id"]),
			"title":        pxStr(r["title"]),
			"artist":       "Smithsonian",
			"album":        "Smithsonian Open Access",
			"duration":     nil,
			"format":       "link",
			"audioQuality": "Link-out CC0/free download saja",
			"artworkURL":   "",
			"streamURL":    link,
			"license":      "CC0",
			"licenseURL":   "",
			"sourceURL":    link,
			"downloadable": false,
			"linkOut":      true,
			"provider":     "smithsonian",
		})
	}
	return out
}
