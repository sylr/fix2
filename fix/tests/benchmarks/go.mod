module github.com/sylr/fix2/fix/tests/benchmarks

go 1.27

require (
	github.com/quickfixgo/quickfix v0.9.13
	github.com/shopspring/decimal v1.6.0
	github.com/sylr/fix2 v0.1.0
)

require (
	github.com/dave/jennifer v1.7.1 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/pires/go-proxyproto v0.16.0 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/quagmt/udecimal v1.13.0 // indirect
	github.com/spf13/cobra v1.10.2 // indirect
	github.com/spf13/pflag v1.1.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

// fix2 is developed alongside: the benchmarks build against the copy in the
// repository.
replace github.com/sylr/fix2 => ../../..

tool (
	github.com/quickfixgo/quickfix/cmd/generate-fix
	github.com/sylr/fix2/cmd/fix2gen
)
