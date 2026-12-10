//! Contain's in-process entry point. Copied into openvmm_entry at build time.

use crate::cli_args::Options;
use crate::repl::ReplResources;
use crate::vm_controller::{VmControllerEvent, VmControllerRpc};
use anyhow::Context as _;
use clap::Parser as _;
use futures::channel::oneshot;
use futures::{FutureExt as _, StreamExt as _};
use std::ffi::OsString;
use std::io::Write;
use std::sync::OnceLock;

static TRACING: OnceLock<Result<(), String>> = OnceLock::new();

/// Runs the CLI or RPC entry point with caller-owned arguments, logging and stop.
pub fn run<Writer: Write + 'static>(arguments: Vec<OsString>, stop: oneshot::Receiver<()>, writer: impl Fn() -> Writer + Send + Sync + 'static) -> anyhow::Result<i32> {
	#[cfg(windows)]
	pal::windows::disable_hard_error_dialog();

	initialize_tracing(writer)?;

	let mut options = Options::try_parse_from(arguments)?;
	options.single_process = true;

	tracing::info!(version = openvmm_build_info::get().version());

	if let Some(rpc) = options.rpc {
		return futures::executor::block_on(run_rpc(&rpc.path, stop));
	}

	pal_async::DefaultPool::run_with(async |driver| crate::run_control(&driver, options, Some(stop)).await)
}

pub(crate) async fn run_headless(mut resources: ReplResources, stop: oneshot::Receiver<()>) -> anyhow::Result<i32> {
	let mut stop = stop.fuse();
	let code = loop {
		let event = futures::select! {
			_ = stop => break 0,
			event = resources.vm_controller_events.next().fuse() => event,
		};
		match event {
			Some(VmControllerEvent::ExitRequested { code }) => break code,
			Some(VmControllerEvent::WorkerStopped { error }) => break i32::from(error.is_some()),
			Some(VmControllerEvent::GuestHalt(reason)) => tracing::info!(reason, "guest halted"),
			Some(VmControllerEvent::VncWorkerStopped { .. }) => {},
			None => break 1,
		}
	};

	let controller = resources.vm_controller.clone();

	// Device RPC senders keep workers alive; release them before joining.
	drop(resources);
	controller.send(VmControllerRpc::Quit);

	Ok(code)
}

async fn run_rpc(socket_path: &std::path::Path, stop: oneshot::Receiver<()>) -> anyhow::Result<i32> {
	let listener = unix_socket::UnixListener::bind(socket_path).context("bind RPC socket")?;
	let (sender, receiver) = mesh::oneshot();
	let parameters = crate::ttrpc::Parameters {
		listener: listener,
		transport: crate::ttrpc::RpcTransport::Ttrpc,
		exit_code: sender,
	};

	let mut worker = mesh_worker::launch_local_worker::<crate::ttrpc::TtrpcWorker>(parameters).await?;

	let stopped = futures::select! {
		result = worker.join().fuse() => {
			result?;

			false
		},
		_ = stop.fuse() => true,
	};
	if stopped {
		worker.stop();
		worker.join().await?;
	}

	receiver.await.context("RPC worker did not report an exit code")
}

fn initialize_tracing<Writer: Write + 'static>(writer: impl Fn() -> Writer + Send + Sync + 'static) -> anyhow::Result<()> {
	let tracing = TRACING.get_or_init(|| {
		let filter = tracing_subscriber::EnvFilter::try_from_env("OPENVMM_LOG");
		let filter = filter.unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info,paravisor_log=trace"));
		let subscriber = tracing_subscriber::fmt().with_env_filter(filter).with_ansi(false).with_writer(writer);

		subscriber.try_init().map_err(|error| error.to_string())
	});
	if let Err(error) = tracing {
		anyhow::bail!("initialize tracing: {error}");
	}

	Ok(())
}
