#!/usr/bin/env bash
# Standalone MinGW cross build of the host renderer, without test drivers.
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
build="$root/.build/gfxstream"
dest="$root/internal/openvmm/lib/windows_amd64"
mkdir -p "$build" "$dest"
cd "$build"
rev=f2a035a1d2cbc05f77c235b4ea6654f0c2610ae5
sha=d0f4e01af8b7fccb5f316fb31f1c2e1cd3cc4e2c41fc27b7eff711e4d95a496c
if [[ ! -f $rev.tgz ]]; then
    curl -fsSL --retry 3 "https://codeload.github.com/google/gfxstream/tar.gz/$rev" -o "$rev.tgz"
fi
echo "$sha  $rev.tgz" | sha256sum -c -
if [[ ! -f src/.prepared-$rev ]]; then
    rm -rf src obj
    mkdir src
    tar -xzf "$rev.tgz" --strip-components=1 -C src
    (
        cd src
        sed -i '/^    msvc\.cpp$/d; s/Shlwapi/shlwapi/' common/base/CMakeLists.txt
        sed -i 's/D3d9\.lib/d3d9/; /^    gfxstream_backend$/{n;s/^    SHARED$/    STATIC/;}' host/CMakeLists.txt
        sed -i 's/BaseTsd\.h/basetsd.h/' host/include/render-utils/stream.h
        # Pagefile sections require INVALID_HANDLE_VALUE. Make them anonymous:
        # only the exported handles are used and names are guessable.
        sed -i 's/^            mFile,$/            mShareType == ShareType::FILE_BACKED ? mFile : INVALID_HANDLE_VALUE,/; s/^            objectName);/            nullptr);/' common/base/SharedMemory_win32.cpp
        touch ".prepared-$rev"
    )
fi
flags="-O1 -g0 -w -include cstdint -include cstring -include algorithm -include limits"
flags+=" -include mutex -include utility -include cstdio -include memory -include array"
cmake -S src -B obj -G Ninja -DCMAKE_SYSTEM_NAME=Windows -DCMAKE_SYSTEM_PROCESSOR=x86_64 \
    -DCMAKE_TRY_COMPILE_TARGET_TYPE=STATIC_LIBRARY -DCMAKE_AR="$(command -v x86_64-w64-mingw32-ar)" \
    -DCMAKE_RANLIB="$(command -v x86_64-w64-mingw32-ranlib)" \
    -DCMAKE_C_COMPILER="$root/native/zig-windows" \
    -DCMAKE_CXX_COMPILER="$root/native/zig-windows;c++" -DCMAKE_CXX_FLAGS="$flags"
cmake --build obj --target gfxstream_backend -j "${JOBS:-4}"
{
    echo 'create gfxstream.a'
    find obj -name '*.a' -print | sort | sed 's/^/addlib /'
    echo save
    echo end
} | x86_64-w64-mingw32-ar -M
# Go validates every archive member and requires standard COFF.
x86_64-w64-mingw32-objcopy -O pe-x86-64 gfxstream.a "$dest/libgfxstream.a"
