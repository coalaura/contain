"""Build the relocatable guest desktop from Alpine's package closure."""
import gzip
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile

root = Path("/run/d")
lib = root / "l"
bin_dir = root / "b"
lib.mkdir(parents=True)
bin_dir.mkdir()
loader = "ld-musl-x86_64.so.1"
shutil.copy("/lib/" + loader, lib)
for name in ("GL/libGL.so.1", "GLX/libGLX.so.0", "GLdispatch/libGLdispatch.so.0"):
    shutil.copy(Path("build/src") / name, lib)

for name in ("Xvnc", "jwm", "xterm", "xkbcomp"):
    program = bin_dir / name
    shutil.copy("/usr/bin/" + name, program)
    if name == "Xvnc":
        # Xorg compiles these helper paths into the server. Keep ELF offsets intact.
        data = program.read_bytes()
        for old, new in ((b"/usr/bin", b"/run/d/b"), (b"/usr/share/X11/xkb", b"/run/d/xkb"),
                         (b"/var/lib/xkb/", b"/run/d/k/")):
            if old + b"\0" not in data:
                raise RuntimeError(f"missing XKB path: {old}")
            data = data.replace(old + b"\0", new.ljust(len(old)+1, b"\0"))
        program.write_bytes(data)
    subprocess.run(["patchelf", "--set-interpreter", str(lib / loader),
                    "--force-rpath", "--set-rpath", str(lib), program], check=True)
    links = subprocess.check_output(["ldd", program], text=True, env=dict(os.environ, LD_LIBRARY_PATH=str(lib)))
    for line in links.splitlines():
        if " => " in line:
            soname, _, path, *_ = line.split()
            if Path(path).parent != lib and Path(path).name != loader:
                shutil.copy(path, lib / soname)

shutil.copytree("/usr/share/X11/xkb", root / "xkb")
shutil.copytree("/etc/terminfo/x", root / "terminfo/x")
# Firefox content processes can read fonts under XDG_DATA_DIRS/fonts.
fonts = root / "share/fonts"
fonts.mkdir(parents=True)
for name in ("DejaVuSans", "DejaVuSans-Bold", "DejaVuSansMono", "DejaVuSansMono-Bold"):
    shutil.copy("/usr/share/fonts/dejavu/" + name + ".ttf", fonts)
(root / "fonts.conf").write_text("""<fontconfig>
<cachedir>/run/d/cache</cachedir>
<include ignore_missing="yes">/etc/fonts/fonts.conf</include>
<dir>/run/d/share/fonts</dir>
<dir>/usr/share/fonts</dir>
<alias><family>system-ui</family><default><family>sans-serif</family></default></alias>
<alias><family>sans-serif</family><default><family>DejaVu Sans</family></default></alias>
<alias><family>monospace</family><default><family>DejaVu Sans Mono</family></default></alias>
</fontconfig>""")

# GTK reads per-user settings after these desktop defaults.
for version, setting in (("3.0", "gtk-application-prefer-dark-theme=1"),
                         ("4.0", "gtk-interface-color-scheme=dark")):
    directory = root / "xdg" / ("gtk-" + version)
    directory.mkdir(parents=True)
    (directory / "settings.ini").write_text(f"[Settings]\n{setting}\n")
source = Path(__file__).parent
for name in ("jwm.xml", "alpine.svg", "terminal.svg"):
    shutil.copyfile(source / name, root / name)
shutil.copyfile(source / "terminal", bin_dir / "terminal")
(bin_dir / "terminal").chmod(0o755)

files = sorted(p for p in root.rglob("*") if p.is_file())
if sum(p.stat().st_size for p in files) > 128 << 20:
    raise RuntimeError("desktop runtime exceeds guest budget")
with gzip.GzipFile(fileobj=sys.stdout.buffer, mode="wb", mtime=0, compresslevel=6) as output:
    with tarfile.open(fileobj=output, mode="w|") as archive:
        for path in files:
            info = tarfile.TarInfo(path.relative_to(root).as_posix())
            info.size = path.stat().st_size
            info.mode = 0o755 if path.stat().st_mode & 0o111 else 0o644
            with path.open("rb") as source:
                archive.addfile(info, source)
