module binggantv

go 1.27.4

tool github.com/egoist/mygo/cmd/mygo

require (
	github.com/MoeForge/moego v0.1.0-alpha.5
	github.com/ebitengine/purego v0.11.1
	github.com/egoist/mygo v1.0.0-beta.2
	github.com/klauspost/compress v1.18.6
	github.com/lobehub/lobe-mygo v0.0.0-20261116124832-d88b4ad7f238
	github.com/ncruces/go-sqlite3 v0.38.1
	github.com/ulikunitz/xz v0.5.15
	github.com/wlynxg/chardet v1.0.5
	golang.org/x/image v0.46.0
	golang.org/x/net v0.62.0
	golang.org/x/sys v0.50.0
	golang.org/x/text v0.44.0
)

require (
	github.com/ProtonMail/go-crypto v1.4.1 // indirect
	github.com/cloudflare/circl v1.6.2 // indirect
	github.com/go-text/typesetting v0.3.5 // indirect
	github.com/ncruces/go-sqlite3-wasm/v6 v6.7.35401 // indirect
	github.com/ncruces/julianday v1.0.0 // indirect
	go.digitalxero.dev/rpm v0.3.4 // indirect
	golang.org/x/crypto v0.59.0 // indirect
)

replace github.com/lobehub/lobe-mygo => ./third_party/lobe-mygo
