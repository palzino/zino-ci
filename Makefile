alpine:
	ssh root@192.168.0.243 'PATH=/usr/local/go/bin:$$PATH && cd /root/zino-ci && BEFORE=$$(git rev-parse HEAD) && git pull && [ "$$BEFORE" = "$$(git rev-parse HEAD)" ] || (go build -o zino-ci cmd/server/main.go; rc-service zino-ci stop; mv main main.backup; mv zino-ci main; rc-service zino-ci start)'
