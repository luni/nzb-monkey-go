module github.com/Tensai75/nntpDirectSearch

go 1.25.0

require (
	github.com/Tensai75/nntp v0.1.6
	github.com/Tensai75/nntpPool v0.1.4
	github.com/Tensai75/nzbparser v0.1.0
	github.com/Tensai75/subjectparser v0.1.1
)

require (
	golang.org/x/net v0.25.0 // indirect
	golang.org/x/text v0.15.0 // indirect
)

// vendored in nzb-monkey-go: use the sibling copies
replace (
	github.com/Tensai75/nntp => ../nntp
	github.com/Tensai75/nntpPool => ../nntpPool
)
