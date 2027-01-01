#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
archive=guest/desktop.tar.gz
trap 'rm -f "$archive.tmp"' EXIT
docker run --rm --platform linux/amd64 -v "$PWD/desktop:/src:ro" alpine:3.25.1 sh -ec '
    {
        apk add --no-cache tigervnc jwm xterm font-dejavu xkbcomp patchelf python3 build-base meson ninja libx11-dev libxext-dev xorgproto curl
        cd /tmp
        # Keep the base desktop independent of Mesa. GPU sessions supply a GLX provider under /run/gpu.
        curl -fsSL https://codeload.github.com/NVIDIA/libglvnd/tar.gz/refs/tags/v1.7.0 -o gl.tar.gz
        echo "073e7292788d4d3eeb45ea6c7bdcce9bfdb3b3eef8d7dbd47f2f30dce046ef98  gl.tar.gz" | sha256sum -c -
        tar xzf gl.tar.gz
        cd libglvnd-1.7.0
        meson setup build --buildtype=release -Dx11=enabled -Degl=false -Dgles1=false -Dgles2=false
        ninja -C build
    } >&2
    jwm -p -f /src/jwm.xml >&2
    python3 /src/package.py
' >"$archive.tmp"
mv "$archive.tmp" "$archive"
