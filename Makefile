build:
	go build -o pandause .
	swiftc -O driver/macos.swift -o sg-macos

test:
	go test -v ./...

run:
	go run .
