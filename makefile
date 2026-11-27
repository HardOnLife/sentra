APP_NAME := sentra
BIN_DIR := bin
BINARY := $(BIN_DIR)/$(APP_NAME)
LDFLAGS := -s -w

.PHONY: all build install uninstall clean

all: build

build:
	@mkdir -p $(BIN_DIR)
	go build -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/sentra

install: build
	./$(BINARY) --install-desktop

uninstall:
	./$(BINARY) --uninstall
	rm -f $(HOME)/.local/bin/$(APP_NAME)
	rm -f $(HOME)/.config/systemd/user/sentra.service
	-systemctl --user daemon-reload

clean:
	rm -rf $(BIN_DIR)