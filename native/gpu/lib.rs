//! Render-only virtio-gpu for Contain's embedded Windows VM.
#![cfg(windows)]

mod renderer;

use anyhow::Context;
use futures::future::{self, BoxFuture};
use futures::stream::FuturesUnordered;
use futures::{FutureExt, StreamExt};
use guestmem::{GuestMemory, MappedMemoryRegion};
use inspect::InspectMut;
use pal_async::wait::PolledWait;
use renderer::Renderer;
use std::sync::{Arc, Mutex};
use task_control::{AsyncRun, Cancelled, InspectTaskMut, StopTask, TaskControl};
use virtio::queue::QueueState;
use virtio::resolve::{ResolvedVirtioDevice, VirtioResolveInput};
use virtio::spec::{VirtioDeviceFeatures, VirtioDeviceType};
use virtio::{
    ConfigRevision, DeviceTraits, DeviceTraitsSharedMemory, QueueResources, VirtioDevice,
    VirtioQueue, VirtioQueueCallbackWork,
};
use virtio_resources::gpu::GpuHandle;
use vm_resource::kind::VirtioDeviceHandle;
use vm_resource::{ResolveResource, declare_static_resolver};
use vmcore::vm_task::VmTaskDriver;

const APERTURE: usize = 256 << 20;
const HEADER: usize = 24;
const MAX_REQUEST: u64 = 4 << 20;

/// Resolve the single renderer owned by this VM process.
pub struct GpuResolver;
declare_static_resolver! { GpuResolver, (VirtioDeviceHandle, GpuHandle), }

impl ResolveResource<VirtioDeviceHandle, GpuHandle> for GpuResolver {
    type Output = ResolvedVirtioDevice;
    type Error = anyhow::Error;

    fn resolve(&self, _: GpuHandle, input: VirtioResolveInput<'_>) -> anyhow::Result<Self::Output> {
        let renderer = Arc::new(Mutex::new(Renderer::new()?));
        Ok(Device {
            driver: input.driver_source.simple(),
            queues: std::array::from_fn(|_| TaskControl::new(Worker)),
            renderer,
        }
        .into())
    }
}

#[derive(InspectMut)]
struct Device {
    driver: VmTaskDriver,
    #[inspect(skip)]
    queues: [TaskControl<Worker, Queue>; 2],
    #[inspect(skip)]
    renderer: Arc<Mutex<Renderer>>,
}

impl VirtioDevice for Device {
    fn traits(&self) -> DeviceTraits {
        DeviceTraits {
            device_id: VirtioDeviceType::GPU,
            // VIRGL (3D transport), RESOURCE_BLOB and CONTEXT_INIT.
            device_features: VirtioDeviceFeatures::new()
                .with_device_specific_low(1 | 1 << 3 | 1 << 4)
                .with_ring_indirect_desc(true)
                .with_ring_event_idx(true),
            max_queues: 2,
            device_register_length: 16,
            shared_memory: DeviceTraitsSharedMemory {
                id: 1,
                size: APERTURE as u64,
            },
        }
    }

    async fn read_config(&mut self, offset: u16, dst: &mut [u8]) -> ConfigRevision {
        let mut bytes = [0; 16];
        bytes[12] = 1; // num_scanouts = 0, num_capsets = 1
        virtio::read_config_bytes(&bytes, offset, dst);
        ConfigRevision::FIXED
    }

    async fn write_registers_u32(&mut self, _: u16, _: u32) {}

    fn set_shared_memory_region(
        &mut self,
        region: &Arc<dyn MappedMemoryRegion>,
    ) -> anyhow::Result<()> {
        self.renderer.lock().unwrap().region = Some(region.clone());
        Ok(())
    }

    async fn start_queue(
        &mut self,
        idx: u16,
        resources: QueueResources,
        features: &VirtioDeviceFeatures,
        initial: Option<QueueState>,
    ) -> anyhow::Result<()> {
        let event = PolledWait::new(&self.driver, resources.event)?;
        let queue = VirtioQueue::new(
            *features,
            resources.params,
            resources.guest_memory.clone(),
            resources.notify,
            event,
            initial,
        )
        .context("GPU queue")?;
        let worker = &mut self.queues[idx as usize];
        worker.insert(
            self.driver.clone(),
            "virtio-gpu",
            Queue {
                queue,
                mem: resources.guest_memory,
                control: idx == 0,
                renderer: self.renderer.clone(),
            },
        );
        worker.start();
        Ok(())
    }

    async fn stop_queue(&mut self, idx: u16) -> Option<QueueState> {
        let worker = &mut self.queues[idx as usize];
        if !worker.has_state() {
            return None;
        }
        worker.stop().await;
        Some(worker.remove().queue.queue_state())
    }

    async fn reset(&mut self) {
        let renderer = self.renderer.clone();
        blocking::unblock(move || renderer.lock().unwrap().clear()).await;
    }
}

struct Worker;
#[derive(InspectMut)]
struct Queue {
    queue: VirtioQueue,
    mem: GuestMemory,
    control: bool,
    #[inspect(skip)]
    renderer: Arc<Mutex<Renderer>>,
}

impl InspectTaskMut<Queue> for Worker {
    fn inspect_mut(&mut self, req: inspect::Request<'_>, state: Option<&mut Queue>) {
        req.respond().merge(state);
    }
}

type Completion = (VirtioQueueCallbackWork, Vec<u8>);

impl Queue {
    fn finish(&mut self, (work, reply): Completion) {
        let size = if work.write(&self.mem, &reply).is_ok() {
            reply.len() as u32
        } else {
            0
        };
        self.queue.complete(work, size);
    }

    async fn process(
        &mut self,
        work: VirtioQueueCallbackWork,
        pending: &mut FuturesUnordered<BoxFuture<'static, Completion>>,
    ) {
        let len = work.get_payload_length(false);
        if !self.control
            || !(HEADER as u64..=MAX_REQUEST).contains(&len)
            || work.get_payload_length(true) < HEADER as u64
        {
            self.queue.complete(work, 0);
            return;
        }
        let mut bytes = vec![0; len as usize];
        if work.read(&self.mem, &mut bytes).ok() != Some(bytes.len()) {
            self.queue.complete(work, 0);
            return;
        }
        // Keep command ordering, but never block the VM executor on a driver
        // call or wait for a fence before processing subsequent submissions.
        let renderer = self.renderer.clone();
        let (mut reply, fence) =
            blocking::unblock(move || renderer.lock().unwrap().execute(&mut bytes)).await;
        if let Some(rx) = fence {
            pending.push(
                async move {
                    if rx.await.is_err() {
                        reply[..4].copy_from_slice(&0x1200u32.to_le_bytes());
                    }
                    (work, reply)
                }
                .boxed(),
            );
        } else {
            self.finish((work, reply));
        }
    }
}

impl AsyncRun<Queue> for Worker {
    async fn run(&mut self, stop: &mut StopTask<'_>, state: &mut Queue) -> Result<(), Cancelled> {
        let mut pending = FuturesUnordered::new();
        loop {
            let item = stop
                .until_stopped(async {
                    if pending.is_empty() {
                        return Ok(state.queue.next().await);
                    }
                    if pending.len() >= 256 {
                        return Err(pending.next().await.unwrap());
                    }
                    match future::select(pending.next(), state.queue.next()).await {
                        future::Either::Left((done, _)) => Err(done.unwrap()),
                        future::Either::Right((work, _)) => Ok(work),
                    }
                })
                .await;
            match item {
                Ok(Ok(Some(Ok(work)))) => state.process(work, &mut pending).await,
                Ok(Err(done)) => state.finish(done),
                other => {
                    // A reset must return every descriptor, including outstanding fences.
                    if state.control {
                        renderer::cancel_fences();
                    }
                    while let Some(done) = pending.next().await {
                        state.finish(done);
                    }
                    return other.map(|_| ());
                }
            }
        }
    }
}
