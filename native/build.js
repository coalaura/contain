import fs from "node:fs";
import path from "node:path";

const root = path.resolve(import.meta.dir, ".."),
	targetOS = process.argv[2],
	prepareOnly = process.argv[3] === "--prepare";

const targets = {
	linux: "x86_64-unknown-linux-gnu",
	windows: "x86_64-pc-windows-gnu",
},
	target = targets[targetOS];

if (typeof target !== "string" || process.argv.length > 4 || (process.argv[3] && !prepareOnly)) {
	throw new Error("usage: bun native/build.js <linux|windows> [--prepare]");
}

const upstream = path.join(root, "native", "openvmm"),
	build = path.join(root, ".build"),
	source = path.join(build, `openvmm-${targetOS}-amd64`),
	patches = path.join(root, "native", "patches"),
	destination = path.join(root, "internal", "openvmm");

prepareSource();

if (!prepareOnly) {
	buildLibrary();
}

function prepareSource() {
	const staged = command(["git", "ls-files", "--stage", "native/openvmm"], root),
		revision = staged.match(/^160000 ([0-9a-f]{40}) 0\t/);

	if (!revision || command(["git", "rev-parse", "HEAD"], upstream).trim() !== revision[1]) {
		throw new Error("initialize the pinned submodule with git submodule update --init native/openvmm");
	}

	command(["git", "diff", "--exit-code", "HEAD", "--"], upstream);

	fs.mkdirSync(build, { recursive: true });
	fs.rmSync(source, { recursive: true, force: true });

	command(["git", "clone", "--quiet", "--no-checkout", upstream, source], root);
	command(["git", "-c", `core.symlinks=${process.platform !== "win32"}`, "checkout", "--quiet", "--detach", revision[1]], source);

	for (const name of fs.readdirSync(patches).filter(name => name.endsWith(".patch")).sort()) {
		const patch = path.join(patches, name);

		command(["git", "apply", "--check", patch], source);
		command(["git", "apply", patch], source);
	}

	fs.copyFileSync(path.join(root, "native", "lib.rs"), path.join(source, "openvmm", "openvmm", "src", "lib.rs"));
	fs.copyFileSync(path.join(root, "native", "workspace.rs"), path.join(source, "openvmm", "openvmm", "src", "workspace.rs"));
	fs.copyFileSync(path.join(root, "native", "embedded.rs"), path.join(source, "openvmm", "openvmm_entry", "src", "embedded.rs"));
	fs.copyFileSync(path.join(root, "native", "processor.rs"), path.join(source, "vmm_core", "virt", "src", "x86", "processor.rs"));

	for (const name of ["lib.rs", "renderer.rs"]) {
		const directory = path.join(source, "vm/devices/virtio/virtio_gpu/src");

		fs.mkdirSync(directory, { recursive: true });
		fs.copyFileSync(path.join(root, "native/gpu", name), path.join(directory, name));
	}

	console.log(`Prepared OpenVMM ${revision[1]} for ${target}`);
}

function buildLibrary() {
	const protoc = Bun.which(process.env.PROTOC ?? "protoc");

	if (!protoc) {
		throw new Error("protoc not found: install the Protocol Buffers compiler or set PROTOC to its executable path");
	}

	const environment = {
		...process.env,
		CONTAIN_EMBEDDED: "1",
		CARGO_TARGET_DIR: path.join(build, "cargo"),
		PROTOC: protoc,
	};

	if (targetOS === "linux") {
		if (!Bun.which("zig")) {
			throw new Error("zig not found: install the Zig version used by builder and add it to PATH");
		}

		// Match builder's GNU sysroot instead of using the build host's glibc headers.
		const compiler = path.join(root, "native", "zig-cc");

		environment.CC_x86_64_unknown_linux_gnu = compiler;
		environment.CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER = compiler;
	}

	const args = ["cargo", "rustc", "--color", "never", "--message-format=json-render-diagnostics", "--locked", "--release", "--target", target, "--package", "openvmm", "--lib", "--no-default-features", "--features", "virt_kvm,virt_whp,net_consomme,vendored_crypto", "--", "--print=native-static-libs"];

	const result = Bun.spawnSync(args, {
		cwd: source,
		env: environment,
		stdout: "pipe",
		stderr: "pipe",
	});

	const diagnostics = result.stderr.toString();

	process.stderr.write(diagnostics);

	if (result.exitCode !== 0 || result.error) {
		throw new Error(`OpenVMM build failed: ${result.error ?? result.exitCode}`);
	}

	let libraries = [...diagnostics.matchAll(/native-static-libs: (.+)/g)].at(-1)?.[1].trim();

	if (!libraries || !libraries.split(/\s+/).every((flag) => /^-l[\w:.-]+$/.test(flag))) {
		throw new Error("missing or unsupported Rust native linker flags");
	}

	const libraryDirectory = path.join(destination, "lib", `${targetOS}_amd64`);

	fs.rmSync(libraryDirectory, { recursive: true, force: true });
	fs.mkdirSync(libraryDirectory, { recursive: true });

	// Go rejects LLVM bitcode sections, even when the archive also contains native code.
	const objcopy = process.env.OBJCOPY ?? (targetOS === "windows" && process.platform !== "win32" ? "x86_64-w64-mingw32-objcopy" : "objcopy");

	command([objcopy, "--remove-section=.llvmbc", "--remove-section=.llvmcmd", path.join(environment.CARGO_TARGET_DIR, target, "release", "libopenvmm.a"), path.join(libraryDirectory, "libopenvmm.a")], root);
	copyNativeLibraries(result.stdout.toString(), libraries, libraryDirectory);

	if (targetOS === "windows") {
		// rustc normally gets the GCC unwinder from its linker driver; Zig does not supply it.
		const compiler = process.platform === "win32" ? "gcc" : "x86_64-w64-mingw32-gcc",
			unwinder = command([compiler, "-print-file-name=libgcc_eh.a"], root).trim();

		if (!path.isAbsolute(unwinder) || !fs.existsSync(unwinder)) {
			throw new Error("MinGW static unwinder not found: install the MinGW-w64 GCC toolchain");
		}

		fs.copyFileSync(unwinder, path.join(libraryDirectory, "libgcc_eh.a"));

		command(["bash", path.join(root, "native/gpu/build.sh")], root);

		libraries = `-lgfxstream -lstdc++ -lwinpthread -ld3d9 -lshlwapi -luser32 -ladvapi32 ${libraries} -lgcc_eh`;
	}

	const registrations = extractRegistrations(libraryDirectory),
		objects = registrations.map((filename) => `"\${SRCDIR}/lib/${targetOS}_amd64/${filename}"`).join(" "),
		link = `// Code generated by native/build.js; DO NOT EDIT.\n//go:build cgo && ${targetOS} && amd64\n\npackage openvmm\n\n/*\n#cgo LDFLAGS: ${objects} -L\${SRCDIR}/lib/${targetOS}_amd64 -lopenvmm ${libraries}\n*/\nimport "C"\n`;

	fs.writeFileSync(path.join(destination, `link_${targetOS}_amd64.go`), link);

	console.log(`Built embedded OpenVMM for ${targetOS}/amd64`);
}

function extractRegistrations(libraryDirectory) {
	const prefix = targetOS === "windows" && process.platform !== "win32" ? "x86_64-w64-mingw32-" : "",
		objdump = process.env.OBJDUMP ?? `${prefix}objdump`,
		archiver = process.env.AR ?? `${prefix}ar`,
		sections = command([objdump, "-h", "libopenvmm.a"], libraryDirectory),
		registrations = new Set();

	let member;

	for (const line of sections.split("\n")) {
		const header = line.match(/^(.+):\s+file format /);

		if (header) {
			member = header[1];
		} else if (/^\s*\d+\s+\.?linkme_/.test(line)) {
			if (!member || path.basename(member) !== member || !member.endsWith(".o")) {
				throw new Error(`unsupported Rust registration archive member: ${member}`);
			}

			registrations.add(member);
		}
	}

	if (registrations.size === 0) {
		throw new Error("missing Rust linkme registration objects");
	}

	// Link registration-only objects directly, before the archive, so probes and resolvers survive.
	// Whole-archive would also load duplicate Windows import definitions bundled by Rust.
	command([archiver, "x", "libopenvmm.a", ...registrations], libraryDirectory);

	return [...registrations];
}

function copyNativeLibraries(output, libraries, libraryDirectory) {
	const directories = new Set();

	for (const line of output.trim().split("\n")) {
		const message = JSON.parse(line);

		if (message.reason === "build-script-executed") {
			for (const directory of message.linked_paths) {
				directories.add(directory.replace(/^(native|all)=/, ""));
			}
		}
	}

	// Rust dependencies can supply import archives that the Go toolchain does not have.
	for (const flag of libraries.split(/\s+/)) {
		const name = flag.slice(2),
			filenames = name.startsWith(":") ? [name.slice(1)] : [`lib${name}.a`, `lib${name}.dll.a`];

		for (const directory of directories) {
			const filename = filenames.find((candidate) => fs.existsSync(path.join(directory, candidate)));

			if (filename) {
				fs.copyFileSync(path.join(directory, filename), path.join(libraryDirectory, filename));

				break;
			}
		}
	}
}

function command(args, cwd) {
	const result = Bun.spawnSync(args, {
		cwd: cwd,
		env: { ...process.env, LC_ALL: "C" },
		stdout: "pipe",
		stderr: "pipe",
	});

	if (result.exitCode !== 0 || result.error) {
		throw new Error(`${args.join(" ")}: ${result.error ?? result.stderr.toString()}`);
	}

	return result.stdout.toString();
}
