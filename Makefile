APP_NAME  := tepra-print
BUILD_DIR := build
BIN       := $(BUILD_DIR)/$(APP_NAME)
SRC       := ./src

GO        := go
GOFLAGS   ?=
LDFLAGS   := -s -w

PREFIX    ?= /usr/local
BINDIR    := $(PREFIX)/bin
UDEV_RULE := /etc/udev/rules.d/99-tepra-sr520.rules

.DEFAULT_GOAL := all

.PHONY: all tidy build clean install uninstall udev info feed cut help

all: tidy build ## 依存関係の整理とバイナリのビルドを実行

tidy: ## go.mod / go.sum の依存関係を整理
	$(GO) mod tidy

build: ## build/tepra-print に実行バイナリを生成
	mkdir -p $(BUILD_DIR)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BIN) $(SRC)

clean: ## ビルド成果物を削除
	rm -rf $(BUILD_DIR)

install: build ## /usr/local/bin にバイナリをインストール (要sudo)
	install -d $(BINDIR)
	install -m 0755 $(BIN) $(BINDIR)/$(APP_NAME)

uninstall: ## インストール済みバイナリを削除 (要sudo)
	rm -f $(BINDIR)/$(APP_NAME)

udev: ## SR520 (0d8a:0103) 用のudevルールを作成・反映 (要sudo)
	printf 'SUBSYSTEM=="usb", ATTR{idVendor}=="0d8a", ATTR{idProduct}=="0103", MODE="0666", GROUP="plugdev"\n' > $(UDEV_RULE)
	udevadm control --reload-rules
	udevadm trigger

info: build ## プリンタ情報と装着中のテープ幅を取得
	./$(BIN) -info

feed: build ## テープ送りテストを実行
	./$(BIN) -feed

cut: build ## テープカットテストを実行
	./$(BIN) -cut

help: ## 利用可能なターゲット一覧を表示
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'