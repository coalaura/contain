//! Serve a single authenticated stream on the VM's private VSOCK relay.

use fuse::{FuseOperation, ReplySender, Request, RequestReader, Session};
use std::ffi::{CStr, c_char};
use std::io::{self, BufRead, BufReader, IoSlice, Read, Write};
use std::mem::ManuallyDrop;
use std::net::Shutdown;
#[cfg(unix)]
use std::os::fd::FromRawFd;
#[cfg(windows)]
use std::os::windows::io::{FromRawSocket, OwnedSocket};
use std::sync::{Mutex, RwLock};
use std::thread;
use unix_socket::UnixStream;
use virtiofs::{LxVolumeOptions, VirtioFs};

// OpenVMM negotiates up to 256 pages; allow an extra page for FUSE headers.
const MAX_DATA: u32 = 256 * 4096;
const MAX_FRAME: u32 = MAX_DATA + 4096;

/// # Safety
/// Go pins the connected socket and NUL-terminated host path until all workers return.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn contain_fuse_serve(raw: usize, path: *const c_char, readonly: bool) {
	// Use the very same handle that Go cancels on Windows. Go owns its close.
	#[cfg(unix)]
	let socket = ManuallyDrop::new(unsafe { UnixStream::from_raw_fd(raw as _) });
	#[cfg(windows)]
	let socket = ManuallyDrop::new(UnixStream::from(unsafe { OwnedSocket::from_raw_socket(raw as _) }));

	if let Err(error) = run(&socket, unsafe { CStr::from_ptr(path) }, readonly) {
		let _ = writeln!(super::LogWriter, "FUSE: {error:#}");
	}
}

fn run(socket: &UnixStream, path: &CStr, readonly: bool) -> anyhow::Result<()> {
	socket.set_nonblocking(false)?;
	let path = super::parse_argument(path)?;
	let mut options = LxVolumeOptions::default();
	options.readonly(readonly);
	let session = Session::new(VirtioFs::new(path, Some(&options))?);
	serve(socket, &session);
	Ok(())
}

fn serve(socket: &UnixStream, session: &Session) {
	let input = Mutex::new(BufReader::new(socket));
	let output = Mutex::new(socket);
	let lifecycle = RwLock::new(());

	thread::scope(|scope| {
		for _ in 0..4 {
			scope.spawn(|| {
				let mut sender = Sender(&output);
				loop {
					let mut reader = input.lock().unwrap();
					let Ok(request) = read_request(&mut *reader) else {
						let _ = socket.shutdown(Shutdown::Both);
						break;
					};

					// Hold the input lock across lifecycle transitions. Ordinary requests
					// dispatch concurrently and are matched by the kernel's unique ID.
					if matches!(request.operation(), FuseOperation::Init { .. } | FuseOperation::Destroy {}) {
						let _exclusive = lifecycle.write().unwrap();
						session.dispatch(request, &mut sender, None);
					} else {
						let _active = lifecycle.read().unwrap();
						drop(reader);
						session.dispatch(request, &mut sender, None);
					}
				}
			});
		}
	});
	session.destroy();
}

// Feed the native length field back into Request without staging a second
// copy of FUSE_WRITE payloads. Take prevents crossing into the next request.
fn read_request(reader: &mut impl BufRead) -> io::Result<Request> {
	let mut prefix = [0; 4];
	reader.read_exact(&mut prefix)?;
	let size = u32::from_ne_bytes(prefix);
	if !(size_of::<fuse::protocol::fuse_in_header>() as u32..=MAX_FRAME).contains(&size) {
		return Err(io::ErrorKind::InvalidData.into());
	}

	let mut frame = Frame(prefix.as_slice().chain(reader).take(size.into()));
	let request = Request::new(&mut frame).map_err(|_| io::ErrorKind::InvalidData)?;
	if frame.0.limit() != 0 {
		io::copy(&mut frame.0, &mut io::sink())?;
		if frame.0.limit() != 0 {
			return Err(io::ErrorKind::UnexpectedEof.into());
		}
	}

	// Bound response allocations independently of the size of the input frame.
	let requested = match request.operation() {
		FuseOperation::Read { arg } | FuseOperation::ReadDir { arg } | FuseOperation::ReadDirPlus { arg } => arg.size,
		FuseOperation::GetXAttr { arg, .. } | FuseOperation::ListXAttr { arg } => arg.size,
		FuseOperation::Ioctl { arg, .. } => arg.out_size,
		_ => 0,
	};
	if requested > MAX_DATA {
		return Err(io::ErrorKind::InvalidData.into());
	}
	Ok(request)
}

struct Frame<Reader>(io::Take<Reader>);

impl<Reader: Read> Read for Frame<Reader> {
	fn read(&mut self, data: &mut [u8]) -> io::Result<usize> {
		self.0.read(data)
	}
}

impl<Reader: BufRead> RequestReader for &mut Frame<Reader> {
	fn remaining_len(&self) -> usize {
		self.0.limit() as usize
	}

	fn read_until(&mut self, byte: u8) -> lx::Result<Vec<u8>> {
		let mut data = Vec::new();
		self.0.read_until(byte, &mut data)?;
		if data.pop() != Some(byte) {
			return Err(lx::Error::EINVAL);
		}
		Ok(data)
	}

	fn read_count(&mut self, count: usize) -> lx::Result<Box<[u8]>> {
		if count > self.remaining_len() {
			return Err(lx::Error::EINVAL);
		}
		let mut data = vec![0; count];
		self.read_exact(&mut data)?;
		Ok(data.into_boxed_slice())
	}
}

struct Sender<'a>(&'a Mutex<&'a UnixStream>);

impl ReplySender for Sender<'_> {
	fn send(&mut self, buffers: &[IoSlice<'_>]) -> io::Result<()> {
		let socket = self.0.lock().unwrap();
		let result = write_reply(*socket, buffers);
		if result.is_err() {
			// Session logs send errors but a partial stream frame is unrecoverable.
			let _ = socket.shutdown(Shutdown::Both);
		}
		result
	}
}

fn write_reply(mut socket: &UnixStream, buffers: &[IoSlice<'_>]) -> io::Result<()> {
	let mut written = socket.write_vectored(buffers)?;
	for buffer in buffers {
		if written < buffer.len() {
			socket.write_all(&buffer[written..])?;
			written = 0;
		} else {
			written -= buffer.len();
		}
	}
	Ok(())
}
