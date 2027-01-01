#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
archive=guest/gpu.tar.gz
trap 'rm -f "$archive.tmp"' EXIT
docker run --rm --platform linux/amd64 -v "$PWD/native/gpu:/src:ro" alpine:3.25.1 sh -ec '
    {
        apk add --no-cache build-base meson ninja python3 py3-mako py3-yaml py3-packaging bison flex patchelf curl xz linux-headers libdrm-dev expat-dev eudev-dev zlib-dev zstd-dev vulkan-headers vulkan-loader-dev vulkan-tools mesa-utils xorgproto libx11-dev libxcb-dev libxext-dev libxfixes-dev libxdamage-dev libxrandr-dev libxrender-dev libxxf86vm-dev libxshmfence-dev
        cd /tmp
        curl -fsSL https://archive.mesa3d.org/mesa-26.3.2.tar.xz -o mesa.tar.xz
        echo "a517285df253e605b5f5cb3ed600c2b2d44540e32ce46aa118d244bec89b103d  mesa.tar.xz" | sha256sum -c -
        tar xf mesa.tar.xz
        # Xvnc needs a server GLX provider. Applications use Zink over Gfxstream.
        meson setup build mesa-26.3.2 --prefix=/run/gpu -Dlibdir=lib --buildtype=release \
            -Dvulkan-drivers=gfxstream -Dgallium-drivers=zink,softpipe -Dplatforms=x11 \
            -Dglx=dri -Degl=enabled -Dgbm=enabled -Dopengl=true -Dglvnd=disabled \
            -Dllvm=disabled -Dxmlconfig=disabled -Dvideo-codecs=
        ninja -C build -j4
        DESTDIR=/tmp/stage meson install --no-rebuild -C build
        cc -O2 /src/fill.c -l:libvulkan.so.1 -o gpu-fill
    } >&2
    sh /src/package.sh /tmp/stage/run/gpu/lib gpu-fill ""
' >"$archive.tmp"
mv "$archive.tmp" "$archive"
