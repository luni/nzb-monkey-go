module github.com/Tensai75/nntpPool

go 1.16

require github.com/Tensai75/nntp v0.1.6

// vendored in nzb-monkey-go: use the sibling copy
replace github.com/Tensai75/nntp => ../nntp
