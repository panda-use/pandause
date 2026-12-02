build:
	go build -o stategraph-mcp .
	swiftc -O driver/macos.swift -o sg-macos

test:
	go test -v ./...

run:
	go run .
