module github.com/xdb-dev/xdb/cmd/xdb

go 1.26.0

require (
	github.com/stretchr/testify v1.12.1
	github.com/xdb-dev/xdb v0.0.0
	github.com/xdb-dev/xdb/driver/postgres v0.0.0
	github.com/xdb-dev/xdb/driver/sqlite v0.0.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/ncruces/go-sqlite3 v0.35.6 // indirect
	github.com/ncruces/go-sqlite3-wasm/v6 v6.3.35304 // indirect
	github.com/ncruces/julianday v1.0.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
)

replace (
	github.com/xdb-dev/xdb => ../..
	github.com/xdb-dev/xdb/driver/postgres => ../../driver/postgres
	github.com/xdb-dev/xdb/driver/sqlite => ../../driver/sqlite
)
