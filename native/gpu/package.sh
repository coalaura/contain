#!/bin/sh
# Only expose public graphics libraries through LD_LIBRARY_PATH. Keep the
# bundled C++ runtime, Gallium and other dependencies private to these files.
set -eu
mesa=$1
sysroot=$3
mkdir -p runtime/bin runtime/lib runtime/loader runtime/dri
cp "$2" runtime/bin/gpu-fill
for program in vulkaninfo vkcube glxinfo glxgears; do
    cp "$sysroot/usr/bin/$program" runtime/bin/
done
cp "$sysroot/usr/lib/libvulkan.so.1" runtime/loader/
for name in libGL.so.1 libEGL.so.1 libGLESv2.so.2 libGLESv1_CM.so.1; do
    cp "$mesa/$name" runtime/loader/
done
cp "$mesa/libvulkan_gfxstream.so" runtime/lib/
# Copy the real files. The guest unpacker intentionally rejects links.
for driver in swrast zink; do
    cp "$mesa/dri/${driver}_dri.so" runtime/dri/
done
cd runtime
for file in bin/* loader/* dri/* lib/libvulkan_gfxstream.so; do
    strip --strip-unneeded "$file"
done

dependencies() {
    readelf -d "$1" | sed -n 's/.*Shared library: \[\(.*\)\]/\1/p' | while read -r name; do
        case "$name" in libc.musl-*) continue;; esac
        if [ -f "loader/$name" ] || [ -f "lib/$name" ]; then
            continue
        fi
        if [ -f "$mesa/$name" ]; then
            cp "$mesa/$name" "lib/$name"
            strip --strip-unneeded "lib/$name"
        else
            cp "$sysroot/usr/lib/$name" "lib/$name"
        fi
        dependencies "lib/$name"
    done
}
for file in bin/* loader/* dri/* lib/libvulkan_gfxstream.so; do dependencies "$file"; done
for file in bin/* lib/* loader/* dri/*; do
    patchelf --force-rpath --set-rpath '/run/gpu/lib:/run/gpu/loader' "$file"
done
cat >gfxstream.json <<'JSON'
{"file_format_version":"1.0.0","ICD":{"library_path":"/run/gpu/lib/libvulkan_gfxstream.so","api_version":"1.4.0"}}
JSON
tar -cf - bin/* lib/* loader/* dri/* gfxstream.json | gzip -n
