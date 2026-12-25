# Music Crawler

Satu binary Go yang sangat hemat RAM untuk mencari musik legal dari katalog publik, lalu menyajikannya sebagai addon Stash Android.

Live: https://music-crawler.biezz.my.id

## Kenapa

- Satu binary stdlib Go, tanpa dependensi eksternal, dashboard ter-embed.
- RSS idle sekitar 8 sampai 10 MB dengan `GOMEMLIMIT=64MiB`.
- Hanya katalog publik legal. Tidak ada bypass DRM, langganan, atau token bocoran.
- FLAC resolusi tertinggi muncul duluan: 24 bit 192 kHz di atas 24 bit 96 kHz, lalu 16 bit.
- Setiap hasil dilabeli jujur: kualitas, lisensi, dan sumbernya.

## Layanan

| Path | Isi |
| --- | --- |
| `/` | Dashboard dan dokumentasi provider |
| `/flac` | Addon FLAC: Internet Archive, Wikimedia Commons, Subsonic opsional |
| `/non-flac` | Addon non-FLAC: ccMixter, Audius, LibriVox, Library of Congress, dan lainnya |
| `/atmos` | Demo imersif resmi Dolby, ambisonics dan binaural CC, link-out katalog komersial |
| `/cover/{ia,caa,deezer,subsonic}/{id}` | Redirect sampul album |
| `/meta/search`, `/meta/isrc`, `/meta/related` | Metadata MusicBrainz dan Deezer |
| `/health` | Status layanan |

Format addon mengikuti keluarga Laya dan Mornye: `/manifest.json`, `/search?q=`, `/resolve?title=&artist=`, `/stream/{id}`.

## Pasang di Stash

Tambahkan URL addon **dengan akhiran `/manifest.json`** di pengaturan Stash (wajib untuk Stash Android agar tidak ditolak oleh parser URL; jangan gunakan URL root `/` karena mengembalikan HTML dashboard):

- FLAC: `https://music-crawler.biezz.my.id/flac/manifest.json`
- Non-FLAC: `https://music-crawler.biezz.my.id/non-flac/manifest.json`
- Atmos: `https://music-crawler.biezz.my.id/atmos/manifest.json`

Catatan jujur: lagu komersial di luar katalog legal publik akan jatuh ke fallback Stash. Badge FLAC di katalog bukan bukti lagu diputar sebagai FLAC.

## Build dan jalankan

```sh
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o music-crawler .
PORT=8097 GOMEMLIMIT=64MiB ./music-crawler
```

Butuh Go 1.24 atau lebih baru. Tes:

```sh
go vet ./...
go test ./...
```

## Konfigurasi opsional

Semua lewat environment variable, tidak ada yang wajib. Tanpa key, provider terkait nonaktif bersih.

| Variable | Guna |
| --- | --- |
| `PORT` | Port dengar, default mengikuti kode |
| `PUBLIC_BASE_URL` | URL publik untuk manifest |
| `EUROPEANA_API_KEY` | Provider Europeana |
| `JAMENDO_CLIENT_ID` | Provider Jamendo |
| `PODCASTINDEX_API_KEY`, `PODCASTINDEX_API_SECRET` | Podcast Index |
| `SMITHSONIAN_API_KEY` | Smithsonian |
| `FREESOUND_TOKEN` | Ambisonics CC di `/atmos` |
| `SUBSONIC_URL`, `SUBSONIC_API_KEY`, `SUBSONIC_USER`, `SUBSONIC_PASSWORD` | Library Subsonic milik sendiri |

Jangan pernah commit key asli. Simpan di environment server saja.

## Keamanan

Semua respons membawa header keamanan: HSTS, Content-Security-Policy, X-Frame-Options DENY, X-Content-Type-Options nosniff, Referrer-Policy, dan Permissions-Policy. Ada tesnya di `security_headers_test.go`.

## Struktur

- `main.go`: routing, cache, ranking, dashboard.
- `providers_extra.go`: provider katalog tambahan.
- `providers_meta.go`: metadata, sampul, Subsonic.
- `providers_atmos.go`: layanan imersif.
- `quality.go`: parser kualitas audio dan skor ranking.
- `dashboard.html`: dashboard yang ter-embed ke binary.

## Kredit dan lisensi konten

Konten berasal dari katalog publik masing-masing provider dengan lisensi per item, antara lain Internet Archive, Wikimedia Commons, ccMixter, Audius, LibriVox, Library of Congress, MusicBrainz, dan Deezer. Kredit lengkap ada di dashboard live.

Belum ada berkas lisensi untuk kode repo ini, jadi kode tidak diklaim bebas dipakai ulang.
