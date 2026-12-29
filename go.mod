module github.com/ainsel-project/ainsel-plugin-memory

go 1.26.0

// The patched toolchain govulncheck (ci.yml) needs: go 1.26.0 carries
// reachable stdlib CVEs that 1.26.12 fixes. Bump together with the
// govulncheck gate's expectations.
toolchain go1.26.12

require (
	github.com/golang-jwt/jwt/v5 v5.4.0
	github.com/gorilla/websocket v1.5.3
	github.com/mark3labs/mcp-go v1.10.0
	modernc.org/sqlite v1.64.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/jsonschema-go v0.4.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.2 // indirect
	github.com/spf13/cast v1.7.1 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.14.0 // indirect
	golang.org/x/time v0.14.0 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)
