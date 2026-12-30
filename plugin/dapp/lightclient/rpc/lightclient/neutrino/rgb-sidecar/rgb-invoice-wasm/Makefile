# Build the browser wasm package and (optionally) copy it into the signet demo.
#
# Requirements:
#   rustup target add wasm32-unknown-unknown
#   cargo install wasm-bindgen-cli --version 0.2.127
#   A C compiler that can target wasm32 (secp256k1-sys compiles C). Apple clang cannot; use
#   Homebrew LLVM or Zig via CC_wasm32_unknown_unknown / AR_wasm32_unknown_unknown, e.g.
#     make wasm CC_wasm32_unknown_unknown=/opt/homebrew/opt/llvm/bin/clang \
#               AR_wasm32_unknown_unknown=/opt/homebrew/opt/llvm/bin/llvm-ar

SHELL := /bin/bash

OUT_NAME      := rgb_invoice_wasm
WASM_TARGET   := wasm32-unknown-unknown
DIST          := dist
BUILD_OUT     := target/$(WASM_TARGET)/release
DEMO_ASSETS   := ../../../../../../rgbx/cmd/ci/signet/demo/assets
WASM_BINDGEN  ?= wasm-bindgen

.PHONY: all check-toolchain wasm copy test node-smoke clean

all: copy

check-toolchain:
	@command -v cargo >/dev/null || { echo "error: cargo not found" >&2; exit 1; }
	@rustup target list --installed | grep -qx "$(WASM_TARGET)" || { \
		echo "error: Rust wasm target missing; run: rustup target add $(WASM_TARGET)" >&2; exit 1; }
	@command -v "$(WASM_BINDGEN)" >/dev/null || { \
		echo "error: $(WASM_BINDGEN) not found; run: cargo install wasm-bindgen-cli --version 0.2.127" >&2; exit 1; }

# Build target/wasm32-unknown-unknown/release/rgb_invoice_wasm.wasm and generate JS glue.
wasm: check-toolchain
	cargo build --release --target $(WASM_TARGET)
	mkdir -p $(DIST)
	$(WASM_BINDGEN) --target no-modules --out-dir $(DIST) --out-name $(OUT_NAME) \
		$(BUILD_OUT)/$(OUT_NAME).wasm

# Copy the built package into the demo's assets directory (git-ignored).
copy: wasm
	mkdir -p $(DEMO_ASSETS)
	cp $(DIST)/$(OUT_NAME)_bg.wasm $(DEMO_ASSETS)/rgb-invoice-parser.wasm
	cp $(DIST)/$(OUT_NAME).js $(DEMO_ASSETS)/rgb-invoice-parser.glue.js

test:
	cargo test

node-smoke: wasm
	node tests/node_smoke.js

clean:
	rm -rf $(DIST) target
