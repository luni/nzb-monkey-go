module github.com/Tensai75/nzb-monkey-go

go 1.26.0

require (
	github.com/Tensai75/fslock v0.0.0-20160525022230-4d5c94c67b4b
	github.com/Tensai75/nntp v0.1.6
	github.com/Tensai75/nntpDirectSearch v0.2.3
	github.com/Tensai75/nntpPool v0.1.4
	github.com/Tensai75/nzbparser v0.1.0
	github.com/Tensai75/subjectparser v0.1.1
	github.com/acarl005/stripansi v0.0.0-20180116102854-5a71ef0e047d
	github.com/alexflint/go-arg v1.6.1
	github.com/atotto/clipboard v0.1.4
	github.com/aws/aws-sdk-go-v2 v1.49.0
	github.com/aws/aws-sdk-go-v2/credentials v1.21.7
	github.com/aws/aws-sdk-go-v2/service/s3 v1.117.1
	github.com/dustin/go-humanize v1.1.0
	github.com/fatih/color v1.19.0
	github.com/nilsocket/svach v0.0.2
	github.com/schollz/progressbar/v3 v3.19.1
	github.com/skratchdot/open-golang v0.0.0-20200116055534-eef842397966
	golang.org/x/exp v0.0.0-20261218190411-d2ce13eaf1d9
	golang.org/x/sys v0.51.0
	gopkg.in/ini.v1 v1.68.0
)

// Vendored copies of the Tensai75 NNTP libraries (MIT/BSD licensed).
// thirdparty/nntp adds XZVER compressed overview support and Conn.CloseConn -
// a close that performs no reads on the shared bufio.Reader.
// thirdparty/nntpPool uses CloseConn in NNTPConn.Close instead of
// `go Conn.Quit()`. Upstream Quit() reads the QUIT reply, which races with any
// in-flight read on the same connection and panics inside bufio (slice bounds
// out of range). See commit message and the vendored sources for details;
// patches are meant to go upstream.
replace (
	github.com/Tensai75/nntp => ./thirdparty/nntp
	github.com/Tensai75/nntpPool => ./thirdparty/nntpPool
)

require (
	github.com/alexflint/go-scalar v1.2.0 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.29 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.27 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.11.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.20.15 // indirect
	github.com/aws/smithy-go v1.28.11 // indirect
	github.com/juju/fslock v0.0.0-20160525022230-4d5c94c67b4b // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mitchellh/colorstring v0.0.0-20190213212951-d06e56a500db // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	golang.org/x/net v0.62.0 // indirect
	golang.org/x/term v0.47.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)
