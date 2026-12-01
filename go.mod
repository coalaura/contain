module github.com/coalaura/contain

go 1.27.3

replace github.com/diskfs/go-diskfs => github.com/coalaura/go-diskfs v0.0.0-20261201022950-2b4776996b8f

require (
	github.com/coalaura/plain v1.6.6
	github.com/diskfs/go-diskfs v1.9.5-0.20261122181445-f9c652a4966b
	github.com/goccy/go-yaml v1.19.2
	github.com/urfave/cli/v3 v3.14.0
	golang.org/x/net v0.63.0
	golang.org/x/sys v0.50.0
	golang.org/x/term v0.48.0
	gvisor.dev/gvisor v0.0.0-20261121111754-3eadbee70834
)

require (
	github.com/djherbis/times v1.6.0 // indirect
	github.com/google/btree v1.1.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	golang.org/x/exp v0.0.0-20261121134650-e1094eeca1b5 // indirect
	golang.org/x/time v0.16.0 // indirect
)
