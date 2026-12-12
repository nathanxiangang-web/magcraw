.PHONY: build check test bench

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o magcraw .

test:
	go test -count=1 ./...

check:
	go vet ./...
	go test -race -cover -count=1 ./...
	bash -n install.sh
	bash -n start.sh
	bash -n stop.sh
	shellcheck install.sh start.sh stop.sh
	node --check web/app.js

bench:
	go test -run='^$$' -bench=. -benchmem -count=3 ./...
