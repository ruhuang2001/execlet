module github.com/ruhuang2001/execlet/scripts/goleak-e2e

go 1.27

require (
	github.com/ruhuang2001/execlet v0.0.0
	go.uber.org/goleak v1.3.0
)

require golang.org/x/sys v0.51.0 // indirect

replace github.com/ruhuang2001/execlet => ../..
