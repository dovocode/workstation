#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
grammar_src_dir="${GRAMMAR_SRC_DIR:-$(cd "$script_dir/../tree-sitter-workstation/src" && pwd)}"
wasi_sdk_version="${WASI_SDK_VERSION:-34}"
wasi_sdk_cache_dir="${WASI_SDK_CACHE_DIR:-${TMPDIR:-/tmp}/workstation-wasi-sdk-${wasi_sdk_version}}"

version="$(sed -n 's/^version = "\([^"]*\)"/\1/p' "$script_dir/extension.toml" | head -n 1)"
if [ -z "$version" ]; then
  echo "Unable to determine version from $script_dir/extension.toml" >&2
  exit 1
fi

output_path="${1:-$script_dir/workstation-zed-${version}.tar.gz}"

resolve_wasi_clang() {
  if [ -n "${WASI_SDK_PATH:-}" ] && [ -x "${WASI_SDK_PATH}/bin/clang" ]; then
    printf '%s\n' "${WASI_SDK_PATH}/bin/clang"
    return 0
  fi

  local cached_clang="$wasi_sdk_cache_dir/bin/clang"
  if [ -x "$cached_clang" ]; then
    printf '%s\n' "$cached_clang"
    return 0
  fi

  local os arch platform
  os="$(uname -s)"
  arch="$(uname -m)"
  case "$os:$arch" in
    Darwin:arm64) platform="arm64-macos" ;;
    Darwin:x86_64) platform="x86_64-macos" ;;
    Linux:x86_64) platform="x86_64-linux" ;;
    Linux:aarch64 | Linux:arm64) platform="arm64-linux" ;;
    *)
      echo "Unsupported host for wasi-sdk download: $os $arch" >&2
      exit 1
      ;;
  esac

  local archive="wasi-sdk-${wasi_sdk_version}.0-${platform}.tar.gz"
  local url="https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-${wasi_sdk_version}/${archive}"
  local tmp_download
  tmp_download="$(mktemp -d "${TMPDIR:-/tmp}/wasi-sdk-download.XXXXXX")"

  if ! curl -fsSL "$url" -o "$tmp_download/$archive"; then
    rm -rf "$tmp_download"
    return 1
  fi
  mkdir -p "$wasi_sdk_cache_dir"
  if ! tar -xz --strip-components=1 -f "$tmp_download/$archive" -C "$wasi_sdk_cache_dir"; then
    rm -rf "$tmp_download"
    return 1
  fi
  rm -rf "$tmp_download"

  if [ ! -x "$cached_clang" ]; then
    echo "wasi-sdk archive did not contain bin/clang" >&2
    exit 1
  fi
  printf '%s\n' "$cached_clang"
}

if [ -d "${HOME}/.cargo/bin" ]; then
  PATH="${HOME}/.cargo/bin:${PATH}"
  export PATH
fi

(
  cd "$script_dir"
  cargo build --target wasm32-wasip2 --release
)

wasm_bin="$script_dir/target/wasm32-wasip2/release/zed_workstation.wasm"
if [ ! -f "$wasm_bin" ]; then
  echo "Expected compiled extension binary at $wasm_bin" >&2
  exit 1
fi

wasi_clang="$(resolve_wasi_clang)"

stage_dir="$(mktemp -d "${TMPDIR:-/tmp}/workstation-zed-stage.XXXXXX")"
trap 'rm -rf "$stage_dir"' EXIT

mkdir -p "$stage_dir/grammars" "$stage_dir/languages/workstation"
cp "$script_dir/extension.toml" "$stage_dir/extension.toml"
cp "$wasm_bin" "$stage_dir/extension.wasm"
cp "$script_dir"/languages/workstation/* "$stage_dir/languages/workstation/"

# Compile the Tree-sitter parser with the same WASI flags Zed's ExtensionBuilder uses.
"$wasi_clang" \
  -fPIC -shared -Os \
  -Wl,--export=tree_sitter_workstation \
  -Wl,--max-memory=4294967296 \
  -o "$stage_dir/grammars/workstation.wasm" \
  -I "$grammar_src_dir" \
  "$grammar_src_dir/parser.c"

mkdir -p "$(dirname "$output_path")"
tar -czf "$output_path" -C "$stage_dir" \
  extension.toml \
  extension.wasm \
  grammars/workstation.wasm \
  languages/workstation

printf 'Packaged %s\n' "$output_path"
