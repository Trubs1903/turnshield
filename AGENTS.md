# Panduan agen TurnShield

## Perintah dan prasyarat

Jalankan dari direktori `turnshield/`, bukan `/home/trubs`. Modul Go membutuhkan Go 1.23 atau lebih baru dan hanya memakai pustaka standar, tanpa dependensi modul pihak ketiga. Sidecar transport Rust opsional berada di `cmd/ts-transport/` (`make transport`), bukan bagian logika turn/fold.

| Kebutuhan | Perintah | Catatan |
| --- | --- | --- |
| Build | `make build` | Menghasilkan `./turnshield` dengan `CGO_ENABLED=0`, `-trimpath`, dan linker flags `-s -w`. |
| Tes lengkap | `make test` | Menjalankan `go test ./...`; upstream tes memakai server lokal. |
| Race detector | `make race` | Menjalankan `go test -race ./...`. |
| Analisis statis | `go vet ./...` | Dapat dijalankan tanpa konfigurasi provider. |
| Periksa format tanpa menulis | `gofmt -l ./cmd ./internal` | Output kosong berarti format sesuai. |
| Format | `make fmt` | Menulis ulang berkas Go dalam `cmd/` dan `internal/`. |
| Validasi konfigurasi operasional | `make check` | Melakukan build, lalu membaca `config.json`; bukan pemeriksaan konfigurasi contoh. |
| Jalankan layanan | `make run` | Melakukan build, lalu menjalankan layanan memakai `config.json`. |

`config.json` berisi konfigurasi privat dan diabaikan Git. Untuk memvalidasi [konfigurasi contoh](config.example.json) tanpa kredensial nyata atau panggilan provider, jalankan setelah build:

```sh
XINGCHI_API_KEY=example-upstream-key \
TURNSHIELD_KEY_HERMES=example-tenant-key \
TURNSHIELD_ADMIN_TOKEN=example-admin-token \
./turnshield -config config.example.json -check
```

## Arsitektur dan alur permintaan

- [cmd/turnshield/main.go](cmd/turnshield/main.go): flags, pemuatan konfigurasi, logging JSON, sinyal, dan penghentian HTTP secara tertib.
- [internal/config/config.go](internal/config/config.go): konfigurasi file/runtime, ekspansi `${ENV_VAR}`, pewarisan policy, validasi, dan pencarian tenant.
- [internal/server/server.go](internal/server/server.go): router, transport HTTP upstream, autentikasi, header, serta state bersama. [proxy.go](internal/server/proxy.go) mengoordinasikan seluruh lifecycle; [keypool.go](internal/server/keypool.go) menyimpan kesehatan kredensial; [admin.go](internal/server/admin.go) memuat API statistik dan HTML dashboard, tanpa build frontend terpisah.
- [internal/turns/turns.go](internal/turns/turns.go): penghitungan, normalisasi Responses, folding, cache key, dan klasifikasi error batas turn. Kebijakan kapan melakukan fold berada di server, bukan di algoritme fold.
- [internal/anthropic/](internal/anthropic/): konversi Messages ke Responses serta konversi jawaban JSON/SSE kembali ke format Anthropic.
- [internal/usage/usage.go](internal/usage/usage.go) dan [internal/metrics/metrics.go](internal/metrics/metrics.go): pembacaan penggunaan token provider dan registry Prometheus lokal.
- [internal/redact/redact.go](internal/redact/redact.go): redaksi rahasia opsional per tenant (`redact_secrets`) untuk API key, token, private key, URL credentials, `Bearer`/`Basic`, dan assignment kredensial. Nilai diganti placeholder `[[TS_SECRET_n]]` sebelum keluar ke upstream lalu dipulihkan di respons JSON/SSE; placeholder yang terpecah antar delta SSE disatukan kembali.

Alur utama: autentikasi tenant dan limiter -> baca body maksimum 64 MiB -> deteksi/konversi protokol -> normalisasi dan cache key -> hitung kedua batas -> fold bila perlu -> redaksi rahasia bila `redact_secrets` aktif -> kirim upstream -> penanganan retry -> stream/konversi jawaban (restore placeholder di respons sukses) -> catat penggunaan dan latensi.

Router meneruskan seluruh `/v1/*`, bukan hanya endpoint percakapan. Permintaan tanpa body atau non-POST masuk jalur probe; body yang bukan objek JSON masuk jalur raw. Jangan menganggap semua objek JSON asing diteruskan byte-identik: normalisasi memiliki pemeriksaan bentuk payload, tetapi jalur objek JSON tetap melakukan encoding ulang.

## Invarian folding dan protokol

- Satu model turn adalah satu blok assistant **ditambah setiap function/tool call**. Hasil tool tidak ikut dihitung. Jumlah user message adalah batas independen, bukan sinonim model turn.
- Responses memakai `input`; Chat Completions memakai `messages`. Normalisasi Responses hanya berlaku jika `input` berupa array: `store:false`, hapus `previous_response_id`, pindahkan system/developer ke `instructions`. Jangan menambahkan field Responses ke payload protokol lain.
- Fold mempertahankan standing instructions, isi historis dalam transcript, gambar sebagai content parts nyata, serta jendela terbaru dalam bentuk terstruktur. Item transcript memakai bentuk pesan resmi Codex CLI tanpa penanda gateway. Pertahankan tes marker, output tool 100 KB, gambar, dan repeated folds saat mengubah renderer.
- Pemisahan riwayat mengikuti batas user turn, bukan sembarang indeks atau hasil tool. Jangan memisahkan pasangan call/result atau menghapus seluruh current turn. Satu current turn raksasa dapat tetap melebihi batas; server mencatat oversize, bukan membuang isinya.
- Transcript folded dikirim sebagai satu pesan `message`/`input_text` biasa; blok besar tetap utuh.
- Folding mengubah struktur, bukan membuat ringkasan token. Jangan menganggap `max_input_tokens` menjamin permintaan akan muat dalam context window: estimasinya kasar dan isi lama tetap dibawa.
- Mode cache key `preserve` mempertahankan key klien; `derive` mengisi yang kosong berdasarkan tenant, model, dan user pertama. Header afinitas klien seperti `session_id`, `originator`, dan `openai-beta` perlu tetap diteruskan. Token/cache metrics harus berasal dari jawaban provider, bukan estimasi.

## Streaming, adapter, dan retry

- `wantsStream` memeriksa **header Accept maupun field body `stream`**. Klien dapat mengirim `Accept: application/json` bersama `stream:true`.
- SSE OpenAI biasa diteruskan dengan flush per chunk. Pencatatan usage memakai buffer ekor terbatas, bukan menahan seluruh stream. Adapter Anthropic mengubah event sambil mencerminkan byte upstream untuk accounting.
- Tenant `stream_upstream` adalah jalur berbeda: permintaan Responses non-stream meminta SSE upstream, lalu mengembalikan satu objek JSON dari terminal event. Lihat `aggregateResponsesStream` dan [streamup_test.go](internal/server/streamup_test.go); event delta saja bukan jawaban lengkap.
- Messages Anthropic dikonversi sebelum dihitung/fold. `/v1/messages/count_tokens` dijawab lokal dengan estimasi dan header `X-TurnShield-Estimated`, tanpa memanggil provider. Tidak semua fitur Anthropic memiliki padanan: misalnya stop sequences dan tool server-side tanpa schema tidak diteruskan sebagai field Responses biasa.
- Retry karena batas turn adalah satu jalur fold lebih dalam. Retry transient/kesehatan kredensial adalah jalur terpisah; jangan menyamakan keduanya.
- Implementasi `transient_retry_max` membatasi **jumlah total percobaan** dalam satu perjalanan pool, bukan jumlah tambahan setelah percobaan pertama. Setiap key yang dikembalikan pool dikunjungi paling banyak sekali; satu key saja tidak otomatis mendapat dua percobaan meskipun nilai default dua.
- Pool merotasi key sehat lebih dahulu; key yang sedang cooldown ditempatkan terakhir, bukan mutlak dilarang dicoba. Kesehatan dibagi antar-tenant yang memakai kredensial sama. README yang menyebut primary tetap atau selalu melewati parked key bukan deskripsi lengkap implementasi.
- Pertahankan penghentian retry saat konteks klien dibatalkan dan klasifikasi respons yang tidak layak diulang. Jangan mencatat key mentah; observabilitas pool memakai fingerprint.

## Konfigurasi dan operasi yang mudah keliru

- Decoder menolak field tak dikenal. Tambahan konfigurasi perlu ditelusuri melalui tipe file/runtime/tenant, defaulting, penggunaan, tes, dan dokumentasi yang relevan.
- Angka nol sering berarti **warisi/default**, bukan nonaktif. Contoh penting: `user_cap:0` kembali ke default 20; nilai negatif seperti `-1` menonaktifkan pemeriksaan batas user. `probe_cache_seconds:0` menjadi 30 saat load; nilai negatif menghasilkan TTL nonpositif dan mematikan caching. Periksa implementasi, bukan hanya komentar lama.
- `retry_on_limit` berupa `*bool` agar `false` eksplisit berbeda dari tidak disetel. Pertahankan perbedaan ini saat mengubah defaulting.
- Konfigurasi yang dibuat langsung dalam tes tidak melewati `config.Load`; default policy dan opsi tenant harus disetel sendiri jika pengujian bergantung padanya.
- `redact_secrets` adalah opt-in per tenant dan hanya best-effort: pola berbentuk rahasia disamarkan, isi prompt lain tetap terlihat provider. Respons error tidak dipulihkan (tetap berisi placeholder) agar rahasia tidak bocor ke log. Indikatornya header `X-TurnShield-Redacted` dan metrik `turnshield_secrets_redacted_total`; tes ada di `internal/redact/` dan `internal/server/redact_test.go`.
- `SIGHUP` memuat ulang konfigurasi dan limiter, bukan restart listener. Alamat listen dan pengaturan transport yang hanya dibentuk di `server.New`, misalnya response-header timeout, tidak semuanya diperbarui oleh reload.
- `upstream_timeout` membatasi seluruh exchange; `first_byte_timeout_seconds` menunggu header upstream; `stream_idle_timeout_seconds` menangani keheningan jalur stream. Jangan memperlakukan ketiganya sebagai timeout yang sama.
- Hanya probe GET/HEAD non-Responses tertentu yang di-cache, termasuk sebagian respons error seperti 404. Tidak ada cache jawaban inferensi. `/v1/models` dapat diperkaya dengan kapasitas tenant.
- Bind default adalah loopback. Metrics dari jaringan memerlukan otorisasi admin; endpoint admin bukan tempat memasukkan token lewat query string. Jangan menyalin `config.json`, `.env`, key, atau isi permintaan privat ke log/dokumentasi.

## Pola pengujian dan perubahan

Tes menggunakan `testing` standar, berada dalam package implementasi, dan membangun payload JSON dengan `map[string]any`/`[]any`. Rig di [server_test.go](internal/server/server_test.go) membuat proxy dan upstream `httptest.Server`, menyimpan body yang diterima, lalu memeriksa perilaku dari sisi HTTP. Gunakan rig tersebut untuk perubahan alur proxy; tes adapter, counting, dan usage yang murni tetap berada di package masing-masing.

Untuk regresi, periksa isi yang benar-benar dikirim, bukan hanya status sukses: call/result pairing, current instruction, marker tanpa duplikasi, forwarding header, terminal SSE event, dan angka usage yang relevan. Tes config memakai `t.TempDir()` dan kredensial contoh, bukan konfigurasi operasional. Setelah tes terarah, jalankan `make test`, `make race`, dan `go vet ./...`.

## Deployment dan rujukan lanjutan

[Dockerfile](Dockerfile) membangun binary statis dan berjalan sebagai user non-root; konfigurasi container dibaca dari `/etc/turnshield/config.json`. [Unit systemd](deploy/turnshield.service) memakai binary di `/usr/local/bin/turnshield` dan direktori konfigurasi `/etc/turnshield`, bukan otomatis lokasi checkout. Sesuaikan instalasi dan environment di luar repository sebelum menyalakan layanan; validasi `-check` tidak menyalakan listener.

[README.md](README.md) memuat operasi, konfigurasi, dan integrasi klien; [README.zh-CN.md](README.zh-CN.md) adalah dokumentasi bahasa lain. Untuk default, perilaku pool, dan opsi baru seperti `stream_upstream`, cocokkan dokumentasi dengan kode serta tes saat ini.
