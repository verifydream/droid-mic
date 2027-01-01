SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

BINARY      := bin/droid-mic
INSTALL_DIR := $(HOME)/.local/bin
CACHE_DIR   := $(HOME)/.cache/droid-mic
CERT_DIR    := $(HOME)/.config/droid-mic
PID_FILE    := $(CACHE_DIR)/droid-mic.pid
LOG_FILE    := $(CACHE_DIR)/droid-mic.log

# User-overridable runtime flags
PORT         ?= 8443
BIND         ?=
ALLOW_PASTE  ?= 0
IDLE_TIMEOUT ?= 10m
SINK_NAME    ?= droid_mic
DESC         ?= Droid_Wireless_Mic
NO_QR        ?= 0
ARGS         ?=

RUN_FLAGS := --port $(PORT) --idle-timeout $(IDLE_TIMEOUT) --sink-name $(SINK_NAME) --description $(DESC)
ifneq ($(strip $(BIND)),)
RUN_FLAGS += --bind $(BIND)
endif
ifneq ($(filter 1 true yes on,$(ALLOW_PASTE)),)
RUN_FLAGS += --allow-paste
endif
ifneq ($(filter 1 true yes on,$(NO_QR)),)
RUN_FLAGS += --no-qr
endif
ifneq ($(strip $(ARGS)),)
RUN_FLAGS += $(ARGS)
endif

.PHONY: help \
	start start-paste run start-bg logs stop restart status \
	doctor install uninstall reset-cert clean-pipewire \
	build fmt vet test test-v smoke check clean

help: ## Show this help menu and available override variables
	@echo "droid-mic — local Android-to-Ubuntu wireless mic & Quick Dictate bridge"
	@echo ""
	@awk 'BEGIN {FS = ":.*##"; printf "Usage:\n  make <target> [VAR=value ...]\n"} \
		/^[a-zA-Z0-9_-]+:.*?##/ { printf "  %-16s %s\n", $$1, $$2 } \
		/^##@/ { printf "\n%s\n", substr($$0, 5) }' $(MAKEFILE_LIST)
	@echo ""
	@echo "Override Variables:"
	@echo "  PORT          HTTPS/WSS listen port              (default: $(PORT))"
	@echo "  BIND          Bind IPv4 address                  (default: auto-detected LAN IP)"
	@echo "  ALLOW_PASTE   Enable auto-paste (1/true)         (default: $(ALLOW_PASTE))"
	@echo "  IDLE_TIMEOUT  Auto-mute/disconnect timeout       (default: $(IDLE_TIMEOUT))"
	@echo "  SINK_NAME     PipeWire virtual source sink name  (default: $(SINK_NAME))"
	@echo "  DESC          PipeWire mic description           (default: $(DESC))"
	@echo "  NO_QR         Disable terminal QR code (1/true)  (default: $(NO_QR))"
	@echo "  ARGS          Extra raw flags passed to binary   (default: empty)"
	@echo ""
	@echo "Examples:"
	@echo "  make start PORT=9443"
	@echo "  make start-bg ALLOW_PASTE=1"
	@echo "  make status && make stop"

##@ Daily Use / Lifecycle

start: build ## Build (if needed) and run foreground with QR & override flags
	./$(BINARY) $(RUN_FLAGS)

start-paste: ## Shortcut for `make start ALLOW_PASTE=1`
	@$(MAKE) --no-print-directory start ALLOW_PASTE=1

run: start ## Alias for `start`

start-bg: build ## Run in background (PID/log in ~/.cache/droid-mic) and print URL/QR
	@mkdir -p "$(CACHE_DIR)"
	@if [[ -f "$(PID_FILE)" ]]; then \
		pid="$$(cat "$(PID_FILE)" 2>/dev/null || true)"; \
		if [[ -n "$$pid" ]] && kill -0 "$$pid" 2>/dev/null; then \
			echo "droid-mic is already running (PID $$pid). Use 'make status' or 'make stop'."; \
			exit 1; \
		fi; \
		rm -f "$(PID_FILE)"; \
	fi
	@existing="$$(pgrep -x droid-mic 2>/dev/null | head -n1 || true)"; \
	if [[ -n "$$existing" ]]; then \
		echo "droid-mic is already running (PID $$existing). Use 'make status' or 'make stop'."; \
		exit 1; \
	fi
	@: > "$(LOG_FILE)"
	@nohup ./$(BINARY) $(RUN_FLAGS) >"$(LOG_FILE)" 2>&1 </dev/null & echo $$! >"$(PID_FILE)"
	@pid="$$(cat "$(PID_FILE)")"; \
	ready=0; \
	for _ in $$(seq 1 30); do \
		if ! kill -0 "$$pid" 2>/dev/null; then \
			echo "droid-mic exited early. Log output:"; \
			cat "$(LOG_FILE)"; \
			rm -f "$(PID_FILE)"; \
			exit 1; \
		fi; \
		if grep -q "Pairing URL:" "$(LOG_FILE)" 2>/dev/null; then \
			sleep 0.15; \
			ready=1; \
			break; \
		fi; \
		sleep 0.1; \
	done; \
	echo "droid-mic started in background (PID $$pid)"; \
	echo "Log: $(LOG_FILE)"; \
	if [[ "$$ready" -eq 1 ]]; then \
		echo ""; \
		cat "$(LOG_FILE)"; \
	fi; \
	echo "Next: make status | make logs | make stop"

logs: ## Follow background server logs (tail -f)
	@if [[ ! -f "$(LOG_FILE)" ]]; then \
		echo "No log file at $(LOG_FILE). Start with 'make start-bg' first."; \
		exit 1; \
	fi
	@tail -n 50 -f "$(LOG_FILE)"

stop: ## Gracefully stop droid-mic (SIGTERM) and ensure 0 orphan PipeWire modules
	@pids=""; \
	if [[ -f "$(PID_FILE)" ]]; then \
		pid="$$(cat "$(PID_FILE)" 2>/dev/null || true)"; \
		if [[ -n "$$pid" ]] && kill -0 "$$pid" 2>/dev/null; then \
			pids="$$pid"; \
		fi; \
	fi; \
	for p in $$(pgrep -x droid-mic 2>/dev/null || true); do \
		case " $$pids " in \
			*" $$p "*) ;; \
			*) pids="$$pids $$p" ;; \
		esac; \
	done; \
	pids="$$(echo "$$pids" | xargs || true)"; \
	if [[ -n "$$pids" ]]; then \
		echo "Stopping droid-mic (PID: $$pids)..."; \
		for p in $$pids; do kill -TERM "$$p" 2>/dev/null || true; done; \
		for _ in $$(seq 1 50); do \
			alive=""; \
			for p in $$pids; do \
				if kill -0 "$$p" 2>/dev/null; then alive="$$alive $$p"; fi; \
			done; \
			if [[ -z "$$alive" ]]; then break; fi; \
			sleep 0.1; \
		done; \
		for p in $$pids; do \
			if kill -0 "$$p" 2>/dev/null; then \
				echo "PID $$p did not exit cleanly, sending SIGKILL..."; \
				kill -KILL "$$p" 2>/dev/null || true; \
			fi; \
		done; \
		echo "droid-mic stopped."; \
	else \
		echo "droid-mic is not running."; \
	fi
	@rm -f "$(PID_FILE)"
	@$(MAKE) --no-print-directory clean-pipewire

restart: ## Stop running instance and start again in foreground
	@$(MAKE) --no-print-directory stop
	@$(MAKE) --no-print-directory start

status: ## Show active process (PID/CPU/RAM), PipeWire source/module, and TLS cert
	@echo "=== Process ==="
	@pid=""; \
	if [[ -f "$(PID_FILE)" ]]; then \
		cand="$$(cat "$(PID_FILE)" 2>/dev/null || true)"; \
		if [[ -n "$$cand" ]] && kill -0 "$$cand" 2>/dev/null; then pid="$$cand"; fi; \
	fi; \
	if [[ -z "$$pid" ]]; then \
		pid="$$(pgrep -x droid-mic 2>/dev/null | head -n1 || true)"; \
	fi; \
	if [[ -n "$$pid" ]]; then \
		echo "Status: running (PID $$pid)"; \
		ps -p "$$pid" -o pid,pcpu,pmem,rss,etime,args; \
		if [[ -f "$(LOG_FILE)" ]]; then \
			echo "Log:    $(LOG_FILE)"; \
		fi; \
	else \
		echo "Status: stopped"; \
	fi
	@echo ""
	@echo "=== PipeWire ($(SINK_NAME)) ==="
	@if command -v pactl >/dev/null 2>&1; then \
		srcs="$$(pactl list sources short 2>/dev/null | grep "$(SINK_NAME)" || true)"; \
		mods="$$(pactl list modules short 2>/dev/null | grep "$(SINK_NAME)" || true)"; \
		if [[ -n "$$srcs" ]]; then echo "Sources:"; echo "$$srcs"; else echo "Sources: none"; fi; \
		if [[ -n "$$mods" ]]; then echo "Modules:"; echo "$$mods"; else echo "Modules: none"; fi; \
	else \
		echo "pactl not found"; \
	fi
	@echo ""
	@echo "=== TLS Certificate ==="
	@if [[ -f "$(CERT_DIR)/cert.pem" ]]; then \
		echo "Cert: $(CERT_DIR)/cert.pem"; \
		if command -v openssl >/dev/null 2>&1; then \
			openssl x509 -in "$(CERT_DIR)/cert.pem" -noout -dates -ext subjectAltName 2>/dev/null | sed 's/^/  /'; \
		fi; \
		if [[ -f "$(CERT_DIR)/key.pem" ]]; then \
			echo "Key:  $(CERT_DIR)/key.pem (mode $$(stat -c '%a' "$(CERT_DIR)/key.pem" 2>/dev/null || echo '?'))"; \
		fi; \
	else \
		echo "Cert: not generated yet (will auto-generate at $(CERT_DIR)/ on first start)"; \
	fi

##@ Setup & Maintenance

doctor: ## Check toolchain, PipeWire health, clipboard/paste tools, and LAN IP
	@echo "=== droid-mic doctor ==="
	@status=0; \
	check_req() { \
		if command -v "$$1" >/dev/null 2>&1; then \
			printf "  [OK]   %-10s %s\n" "$$1" "$$(command -v "$$1")"; \
		else \
			printf "  [MISS] %-10s (required)\n" "$$1"; \
			status=1; \
		fi; \
	}; \
	check_opt() { \
		if command -v "$$1" >/dev/null 2>&1; then \
			printf "  [OK]   %-10s %s\n" "$$1" "$$(command -v "$$1")"; \
		else \
			printf "  [OPT]  %-10s not found\n" "$$1"; \
		fi; \
	}; \
	check_req go; \
	check_req pactl; \
	if command -v pw-cat >/dev/null 2>&1; then \
		printf "  [OK]   %-10s %s\n" "pw-cat" "$$(command -v pw-cat)"; \
		check_req pw-link; \
	elif command -v pacat >/dev/null 2>&1; then \
		printf "  [OK]   %-10s %s (fallback)\n" "pacat" "$$(command -v pacat)"; \
	else \
		printf "  [MISS] %-10s neither pw-cat nor pacat found\n" "streamer"; \
		status=1; \
	fi; \
	check_opt pacat; \
	check_opt wl-copy; \
	check_opt xclip; \
	check_opt xsel; \
	check_opt ydotool; \
	check_opt xdotool; \
	if command -v go >/dev/null 2>&1; then \
		printf "  [INFO] %-10s %s\n" "go-ver" "$$(go version)"; \
	fi; \
	if command -v pactl >/dev/null 2>&1 && pactl info >/dev/null 2>&1; then \
		srv="$$(pactl info 2>/dev/null | grep -m1 '^Server Name:' | sed 's/^Server Name:[[:space:]]*//')"; \
		printf "  [OK]   %-10s %s\n" "pipewire" "$$srv"; \
	else \
		printf "  [MISS] %-10s PipeWire/PulseAudio server unreachable\n" "pipewire"; \
		status=1; \
	fi; \
	lan_ip="$$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($$i=="src"){print $$(i+1); exit}}' || true)"; \
	if [[ -z "$$lan_ip" ]]; then \
		lan_ip="$$(hostname -I 2>/dev/null | awk '{print $$1}' || true)"; \
	fi; \
	if [[ -n "$$lan_ip" ]]; then \
		printf "  [OK]   %-10s %s\n" "lan-ip" "$$lan_ip"; \
	else \
		printf "  [WARN] %-10s could not auto-detect LAN IPv4\n" "lan-ip"; \
	fi; \
	exit $$status

install: build ## Build and install binary to ~/.local/bin/droid-mic
	@mkdir -p "$(INSTALL_DIR)"
	install -m 0755 $(BINARY) "$(INSTALL_DIR)/droid-mic"
	@case ":$$PATH:" in \
		*":$(INSTALL_DIR):"*) echo "Installed to $(INSTALL_DIR)/droid-mic" ;; \
		*) echo "Installed to $(INSTALL_DIR)/droid-mic"; \
		   echo "NOTE: $(INSTALL_DIR) is not in your PATH. Add: export PATH=\"$(INSTALL_DIR):\$$PATH\"" ;; \
	esac

uninstall: ## Remove installed binary from ~/.local/bin/droid-mic
	@if [[ -f "$(INSTALL_DIR)/droid-mic" ]]; then \
		rm -f "$(INSTALL_DIR)/droid-mic"; \
		echo "Removed $(INSTALL_DIR)/droid-mic"; \
	else \
		echo "Nothing to remove at $(INSTALL_DIR)/droid-mic"; \
	fi

reset-cert: ## Remove local TLS cert/key in ~/.config/droid-mic so it auto-regenerates
	@rm -f "$(CERT_DIR)/cert.pem" "$(CERT_DIR)/key.pem"
	@echo "Cleared TLS cert/key in $(CERT_DIR)/ (will auto-regenerate on next start)."

clean-pipewire: ## Unload any orphan PipeWire modules matching SINK_NAME
	@if ! command -v pactl >/dev/null 2>&1; then \
		echo "pactl not found, skipping PipeWire cleanup."; \
		exit 0; \
	fi; \
	ids="$$(pactl list modules short 2>/dev/null | awk -v s="$(SINK_NAME)" '$$0 ~ s {print $$1}' || true)"; \
	if [[ -z "$$ids" ]]; then \
		echo "PipeWire clean: 0 orphan modules for '$(SINK_NAME)'."; \
	else \
		for id in $$ids; do \
			echo "Unloading PipeWire module $$id ($(SINK_NAME))..."; \
			pactl unload-module "$$id" || true; \
		done; \
	fi

##@ Development & Quality

build: ## Build pure Go single binary (CGO_ENABLED=0) to bin/droid-mic
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/droid-mic

fmt: ## Format Go source files with gofmt
	gofmt -w .

vet: ## Run go vet ./...
	go vet ./...

test: ## Run race-enabled test suite (uncached)
	go test -race -count=1 ./...

test-v: ## Run verbose race-enabled test suite (uncached)
	go test -race -count=1 -v ./...

smoke: ## Run live PipeWire end-to-end smoke test
	go test -tags=smoke -count=1 -v ./internal/audio -run TestLivePipeWireSmoke

check: vet test build ## Run vet, race tests, build, and portability check
	@if grep -rnE '(/home/[a-zA-Z0-9._-]+|/Users/[a-zA-Z0-9._-]+)' --exclude-dir=.git --exclude=AGENTS.md --exclude-dir=bin .; then \
		echo "FAIL: hardcoded user home path detected above"; \
		exit 1; \
	fi
	@echo "PASS: portability check (0 hardcoded /home/<user> or /Users/<user>)"

clean: ## Remove build artifacts (bin/)
	rm -rf bin/
