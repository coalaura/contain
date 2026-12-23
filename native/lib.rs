//! Contain's C ABI for the in-process OpenVMM entry point.

#![allow(unsafe_code)]

extern crate openvmm_hypervisors as _;
extern crate openvmm_resources as _;

crypto::ensure_single_backend!();

mod workspace;

use anyhow::Context as _;
use futures::channel::oneshot;
use std::ffi::{CStr, OsString, c_char};
use std::io::{self, Write as _};
use std::sync::Mutex;

const WORKER_STACK_SIZE: usize = 8 * 1024 * 1024;

/// Owns cancellation for one invocation across the C ABI.
pub struct Handle {
	sender: Mutex<Option<oneshot::Sender<()>>>,
	receiver: Mutex<Option<oneshot::Receiver<()>>>,
}

struct LogWriter;

static RUNNING: Mutex<()> = Mutex::new(());
static LOG: Mutex<Option<usize>> = Mutex::new(None);

unsafe extern "C" {
	fn contain_openvmm_log(handle: usize, data: *const u8, length: usize);
}

impl io::Write for LogWriter {
	fn write(&mut self, data: &[u8]) -> io::Result<usize> {
		let log = LOG.lock().unwrap();
		if let Some(handle) = *log {
			// The lock keeps the Go handle alive until this callback returns.
			unsafe {
				contain_openvmm_log(handle, data.as_ptr(), data.len());
			}
		}

		Ok(data.len())
	}

	fn flush(&mut self) -> io::Result<()> {
		Ok(())
	}
}

/// Allocates an invocation handle, released by `contain_openvmm_free`.
#[unsafe(no_mangle)]
pub extern "C" fn contain_openvmm_new() -> *mut Handle {
	let (sender, receiver) = oneshot::channel();

	Box::into_raw(Box::new(Handle {
		sender: Mutex::new(Some(sender)),
		receiver: Mutex::new(Some(receiver)),
	}))
}

/// # Safety
/// `handle` must remain allocated for the duration of this call.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn contain_openvmm_stop(handle: *mut Handle) {
	let handle = unsafe { &*handle };
	let sender = handle.sender.lock().unwrap().take();
	if let Some(sender) = sender {
		let _ = sender.send(());
	}
}

/// # Safety
/// Run and all stop calls must have returned, and handle must not be freed before.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn contain_openvmm_free(handle: *mut Handle) {
	drop(unsafe { Box::from_raw(handle) });
}

/// Runs OpenVMM to completion, including worker teardown, without exiting the host.
///
/// # Safety
/// The handle, argument vector, its NUL-terminated strings and the Go log handle must stay valid until this function returns. Each handle may be run only once.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn contain_openvmm_run(handle: *mut Handle, argc: usize, argv: *const *const c_char, log: usize) -> i32 {
	let Ok(_running) = RUNNING.try_lock() else {
		return 1;
	};

	*LOG.lock().unwrap() = Some(log);

	let handle = unsafe { &*handle };
	let arguments = unsafe { std::slice::from_raw_parts(argv, argc) };
	let result = run(handle, arguments);
	let code = match result {
		Ok(code) => code,
		Err(error) => {
			let _ = writeln!(LogWriter, "OpenVMM: {error:#}");

			1
		}
	};

	// The tracing subscriber is global and may outlive this invocation.
	// Clearing under the callback lock makes deleting the Go handle safe.
	*LOG.lock().unwrap() = None;

	code
}

fn run(handle: &Handle, arguments: &[*const c_char]) -> anyhow::Result<i32> {
	let mut parsed_arguments = Vec::with_capacity(arguments.len());

	for argument in arguments {
		// The caller keeps each C string alive until contain_openvmm_run returns.
		let argument = unsafe { CStr::from_ptr(*argument) };
		parsed_arguments.push(parse_argument(argument)?);
	}

	let stop = handle.receiver.lock().unwrap().take().context("invocation already used")?;

	// Clap and VM setup need more stack than a foreign thread may provide.
	let worker = std::thread::Builder::new().name("openvmm".into()).stack_size(WORKER_STACK_SIZE);
	let worker = worker.spawn(move || {
		workspace::run(parsed_arguments, |arguments| openvmm_entry::embedded::run(arguments, stop, || LogWriter))
	})?;

	// A panic cannot confirm worker teardown; abort rather than returning to Go.
	worker.join().unwrap()
}

#[cfg(unix)]
fn parse_argument(argument: &CStr) -> anyhow::Result<OsString> {
	use std::os::unix::ffi::OsStringExt as _;

	Ok(OsString::from_vec(argument.to_bytes().to_vec()))
}

#[cfg(windows)]
fn parse_argument(argument: &CStr) -> anyhow::Result<OsString> {
	let argument = argument.to_str().context("invalid UTF-8 argument")?;

	Ok(OsString::from(argument))
}
