.PHONY: build test run docker-up docker-down logs

build:
	go build -trimpath -ldflags="-s -w" -o deepseek-monitor .

test:
	go test ./...

run: build
	./deepseek-monitor -config ./config.json -data ./data

docker-up:
	docker compose up -d --build

docker-down:
	docker compose down

logs:
	docker compose logs -f
