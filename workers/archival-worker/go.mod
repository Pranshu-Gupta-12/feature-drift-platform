module github.com/feature-drift-platform/workers/archival-worker

go 1.22

// Same sandbox network-allowlist workaround as every other Go module in
// this repo (see packages/auth-middleware/go.mod and
// apps/ingestion-service/go.mod): the build sandbox's egress allowlist
// includes github.com but not golang.org / google.golang.org /
// gopkg.in / proxy.golang.org, so these modules resolve through their
// canonical GitHub mirrors. Not needed in a normal internet-connected
// environment; module versions and content are unchanged either way.
replace google.golang.org/protobuf => github.com/protocolbuffers/protobuf-go v1.34.2

replace golang.org/x/crypto => github.com/golang/crypto v0.28.0

replace golang.org/x/sys => github.com/golang/sys v0.26.0

replace golang.org/x/net => github.com/golang/net v0.30.0

replace golang.org/x/text => github.com/golang/text v0.19.0

replace golang.org/x/term => github.com/golang/term v0.25.0

replace golang.org/x/sync => github.com/golang/sync v0.8.0

replace golang.org/x/xerrors => github.com/golang/xerrors v0.0.0-20191204190536-9bdfabe68543

replace golang.org/x/tools => github.com/golang/tools v0.6.0

replace golang.org/x/mod => github.com/golang/mod v0.21.0

// r3: gopkg.in/yaml.v3 resolves from its canonical module path. The former
// github.com/go-yaml/yaml v3.0.1+incompatible replacement is not a valid
// module version for a standard Go toolchain (proxy.golang.org: 404).

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

require (
	github.com/aws/aws-sdk-go-v2 v1.32.4
	github.com/aws/aws-sdk-go-v2/service/s3 v1.67.0
	github.com/aws/smithy-go v1.22.0
	github.com/jackc/pgx/v5 v5.5.5
	github.com/parquet-go/parquet-go v0.24.0
	github.com/twmb/franz-go v1.18.0
	github.com/twmb/franz-go/pkg/kadm v1.14.0
	github.com/twmb/franz-go/pkg/kfake v0.0.0-20241015012055-0a9996b613b1
	github.com/twmb/franz-go/pkg/kmsg v1.9.0
	google.golang.org/protobuf v1.34.2
)

require (
	github.com/andybalholm/brotli v1.1.0 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.6.6 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.3.23 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.6.23 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.3.23 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.12.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.4.4 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.12.4 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.18.4 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20221227161230-091c0ba34f0a // indirect
	github.com/jackc/puddle/v2 v2.2.1 // indirect
	github.com/klauspost/compress v1.17.11 // indirect
	github.com/mattn/go-runewidth v0.0.15 // indirect
	github.com/olekukonko/tablewriter v0.0.5 // indirect
	github.com/pierrec/lz4/v4 v4.1.21 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	golang.org/x/crypto v0.28.0 // indirect
	golang.org/x/sync v0.8.0 // indirect
	golang.org/x/sys v0.26.0 // indirect
	golang.org/x/text v0.19.0 // indirect
)
