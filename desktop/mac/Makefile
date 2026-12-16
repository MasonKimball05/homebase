# The Homebase Mac app. `make install` builds, signs and opens it.
CACHE := $(HOME)/Library/Caches/HomebaseApp
BUILD := $(CACHE)/build
APP   := $(CACHE)/Homebase.app

# Developer ID, else Apple Development, else ad hoc. A steady signature keeps
# the "open at login" permission across rebuilds.
SIGN ?= $(or $(shell security find-identity -v -p codesigning 2>/dev/null | awk '/"Developer ID Application/ { print $$2; exit }'),$(shell security find-identity -v -p codesigning 2>/dev/null | awk '/"Apple Development/ { print $$2; exit }'),-)

.PHONY: test app install clean

test:
	swift test --scratch-path $(BUILD)

# Wraps the release binary in a .app bundle and signs it. (The icon is drawn
# by scripts/make-icon.swift.)
app:
	swift build -c release --scratch-path $(BUILD)
	rm -rf $(APP)
	mkdir -p $(APP)/Contents/MacOS $(APP)/Contents/Resources
	cp "$$(swift build -c release --scratch-path $(BUILD) --show-bin-path)/Homebase" $(APP)/Contents/MacOS/Homebase
	cp Resources/Info.plist $(APP)/Contents/Info.plist
	cp Resources/Homebase.icns $(APP)/Contents/Resources/Homebase.icns
	codesign --force --sign "$(SIGN)" --options runtime $(APP)
	@codesign -dvv $(APP) 2>&1 | grep -E '^(Authority|Signature)=' | head -1

# Replaces /Applications/Homebase.app and starts it.
install: app
	-pkill -x Homebase
	rm -rf /Applications/Homebase.app
	ditto $(APP) /Applications/Homebase.app
	open /Applications/Homebase.app

clean:
	rm -rf $(CACHE)
