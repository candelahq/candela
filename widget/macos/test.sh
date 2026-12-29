#!/bin/sh
# Compiles the widget with its tests and runs them.
set -eu
cd "$(dirname "$0")"
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
swiftc -D TESTING -parse-as-library -swift-version 5 -target "$(uname -m)-apple-macosx14.0" CandelaWidget.swift Tests.swift -o "$out/tests"
"$out/tests"
