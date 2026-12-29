#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
export PYTHONPATH="$out"
python3 -m grpc_tools.protoc -I. -Iexamples/hello_world/api --python_out="$out" \
  atomos.proto hello.proto worker/v1/worker.proto
python3 -m grpc_tools.protoc -I. --grpc_python_out="$out" worker/v1/worker.proto
export CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-$out/target}"
cargo test --locked --manifest-path worker/rust/Cargo.toml
cargo build --locked --manifest-path worker/rust/Cargo.toml
export ATOMOS_RUST="$CARGO_TARGET_DIR/debug/atomos-greeter"
go test -tags interop -race ./examples/hello_world -count=1 -run '^TestHostedGreeter$' -timeout 90s -v
