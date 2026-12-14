# Develop on the Mac, push to GitHub, then update the desktop from git.
DESKTOP ?= desktop
UPDATE = C:\Users\Admin\projects\homebase\scripts\update.ps1

.PHONY: test windows update

test:
	go vet ./...
	GOOS=windows go vet ./...
	GOOS=linux GOARCH=amd64 go vet ./...
	go test -race ./...

# Cross-compile, just to check the Windows build (the desktop builds its own).
windows:
	mkdir -p dist
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o dist/homebase.exe .

# After `git push`: make update APP=homebase   (or APP=sentinel, APP=jobtracker)
# That updates the Windows desktop. For a Linux host, add its ssh name:
#   make update APP=homebase HOST=mini
update:
	@test -n "$(APP)" || (echo "usage: make update APP=<name>"; exit 1)
ifdef HOST
	ssh $(HOST) "projects/homebase/scripts/update.sh $(APP)"
else
	ssh $(DESKTOP) "powershell -NoProfile -ExecutionPolicy Bypass -File $(UPDATE) -App $(APP)"
endif
