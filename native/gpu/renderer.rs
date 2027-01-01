//! Gfxstream ABI and the Vulkan subset of the Linux virtio_gpu control protocol.
#![allow(unsafe_code)]
use super::{APERTURE, HEADER};
use anyhow::{Context, Result, bail, ensure};
use futures::channel::oneshot;
use guestmem::MappedMemoryRegion;
use std::collections::{BTreeMap, BTreeSet};
use std::ffi::c_void;
use std::os::windows::io::{FromRawHandle, OwnedHandle};
use std::ptr::null;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

const VULKAN: u32 = 3;
const OK: u32 = 0x1100;
const ERROR: u32 = 0x1200;
const FENCE: u32 = 1;
const RING: u32 = 2;

// Mirrors host/include/gfxstream/virtio-gpu-gfxstream-renderer.h at the
// revision in build.sh. The guest never supplies a host pointer or HANDLE.
#[repr(C)]
struct Fence {
    flags: u32,
    id: u64,
    ctx: u32,
    ring: u8,
}
#[repr(C)]
struct External {
    handle: i64,
    kind: u32,
}
#[repr(C)]
struct Command {
    ctx: u32,
    len: u32,
    bytes: *mut u8,
    count: u32,
    fences: *const External,
}
#[repr(C)]
struct Blob {
    mem: u32,
    flags: u32,
    id: u64,
    size: u64,
}

unsafe extern "C" {
    fn stream_renderer_init(params: *mut [u64; 2], count: u64) -> i32;
    fn stream_renderer_teardown();
    fn stream_renderer_get_cap_set(id: u32, version: *mut u32, size: *mut u32);
    fn stream_renderer_fill_caps(id: u32, version: u32, data: *mut u64);
    fn stream_renderer_context_create(ctx: u32, len: u32, name: *const u8, init: u32) -> i32;
    fn stream_renderer_context_destroy(ctx: u32);
    fn stream_renderer_ctx_attach_resource(ctx: u32, id: u32);
    fn stream_renderer_ctx_detach_resource(ctx: u32, id: u32);
    fn stream_renderer_submit_cmd(cmd: *mut Command) -> i32;
    fn stream_renderer_create_blob(
        ctx: u32,
        id: u32,
        blob: *const Blob,
        iov: *const c_void,
        count: u32,
        handle: *const External,
    ) -> i32;
    fn stream_renderer_export_blob(id: u32, handle: *mut External) -> i32;
    fn stream_renderer_resource_map_info(id: u32, cache: *mut u32) -> i32;
    fn stream_renderer_resource_unref(id: u32);
    fn stream_renderer_create_fence(fence: *const Fence) -> i32;
}

// The native renderer is process-global. Keep callback state independent
// of device lifetimes, and never trust guest fence IDs to be unique.
static ACTIVE: AtomicBool = AtomicBool::new(false);
static NEXT: AtomicU64 = AtomicU64::new(1);
static WAITERS: Mutex<BTreeMap<u64, oneshot::Sender<()>>> = Mutex::new(BTreeMap::new());

extern "C" fn signal(_: *mut c_void, fence: &Fence) {
    let tx = WAITERS.lock().unwrap().remove(&fence.id);
    if let Some(tx) = tx {
        let _ = tx.send(());
    }
}

pub(super) fn cancel_fences() {
    WAITERS.lock().unwrap().clear();
}

fn word(b: &[u8], at: usize) -> Result<u32> {
    Ok(u32::from_le_bytes(
        b.get(at..at + 4)
            .context("short GPU request")?
            .try_into()
            .unwrap(),
    ))
}
fn wide(b: &[u8], at: usize) -> Result<u64> {
    Ok(u64::from_le_bytes(
        b.get(at..at + 8)
            .context("short GPU request")?
            .try_into()
            .unwrap(),
    ))
}
fn check(rc: i32) -> Result<()> {
    ensure!(rc == 0, "Gfxstream returned {rc}");
    Ok(())
}

struct Resource {
    size: usize,
    section: Option<OwnedHandle>,
    offset: Option<usize>,
    mappable: bool,
}

pub(super) struct Renderer {
    pub(super) region: Option<Arc<dyn MappedMemoryRegion>>,
    resources: BTreeMap<u32, Resource>,
    contexts: BTreeSet<u32>,
    caps: Vec<u8>,
}

impl Renderer {
    pub(super) fn new() -> Result<Self> {
        ensure!(
            !ACTIVE.swap(true, Ordering::AcqRel),
            "only one Gfxstream device per VM process"
        );
        // Surfaceless, Vulkan, ExternalBlob and SystemBlob. No GLES or window.
        let mut params = [
            [1u64, 1],
            [2, 8 | 32 | 64 | 128],
            [3, signal as *const () as u64],
            [4, 64],
            [5, 64],
        ];
        // SAFETY: parameters are live until init returns, callback is static.
        if let Err(e) =
            check(unsafe { stream_renderer_init(params.as_mut_ptr(), params.len() as u64) })
        {
            ACTIVE.store(false, Ordering::Release);
            return Err(e.context("initialize Vulkan Gfxstream"));
        }
        let mut renderer = Self {
            region: None,
            resources: BTreeMap::new(),
            contexts: BTreeSet::new(),
            caps: vec![],
        };
        let (mut version, mut size) = (0, 0);
        // SAFETY: query this renderer for the size before filling aligned storage.
        unsafe { stream_renderer_get_cap_set(VULKAN, &mut version, &mut size) };
        ensure!((1..=4096).contains(&size), "invalid Vulkan capset");
        let mut caps = vec![0u64; (size as usize).div_ceil(8)];
        // SAFETY: the same immutable capset was queried above.
        unsafe { stream_renderer_fill_caps(VULKAN, 0, caps.as_mut_ptr()) };
        renderer.caps = caps
            .into_iter()
            .flat_map(u64::to_le_bytes)
            .take(size as usize)
            .collect();
        Ok(renderer)
    }

    pub(super) fn clear(&mut self) {
        cancel_fences();
        for ctx in std::mem::take(&mut self.contexts) {
            // SAFETY: one destroy per successfully created context.
            unsafe { stream_renderer_context_destroy(ctx) }
        }
        for id in self.resources.keys().copied().collect::<Vec<_>>() {
            if let Err(err) = self.release(id) {
                tracing::error!(%err, "GPU unmap failed");
            }
        }
    }

    fn unmap(&mut self, id: u32) -> Result<()> {
        let r = self.resources.get_mut(&id).context("unknown resource")?;
        if let Some(offset) = r.offset {
            self.region
                .as_ref()
                .context("missing GPU BAR")?
                .unmap(offset, r.size)?;
            r.offset = None;
        }
        Ok(())
    }

    fn release(&mut self, id: u32) -> Result<()> {
        self.unmap(id)?;
        // SAFETY: unmap verified ownership and removed any guest alias.
        unsafe { stream_renderer_resource_unref(id) }
        self.resources.remove(&id);
        Ok(())
    }

    fn map(&mut self, id: u32, start: usize) -> Result<u32> {
        let region = self.region.as_ref().context("missing GPU BAR")?;
        let r = self.resources.get(&id).context("unknown resource")?;
        ensure!(
            r.mappable && r.offset.is_none(),
            "resource cannot be mapped"
        );
        ensure!(
            start.is_multiple_of(4096) && start <= APERTURE - r.size,
            "invalid GPU offset"
        );
        for other in self.resources.values() {
            if let Some(at) = other.offset {
                ensure!(
                    start + r.size <= at || at + other.size <= start,
                    "overlapping GPU mapping"
                );
            }
        }
        let r = self.resources.get_mut(&id).unwrap();
        let mut cache = 0;
        // SAFETY: live resource, output points to a u32.
        check(unsafe { stream_renderer_resource_map_info(id, &mut cache) })?;
        if r.section.is_none() {
            let mut out = External {
                handle: -1,
                kind: 0,
            };
            // SAFETY: export transfers ownership once. Keep the section for remaps.
            check(unsafe { stream_renderer_export_blob(id, &mut out) })?;
            ensure!(
                out.handle != 0 && out.handle != -1,
                "invalid section handle"
            );
            // SAFETY: this build exports owned Win32 handles.
            let section = unsafe { OwnedHandle::from_raw_handle(out.handle as *mut c_void) };
            ensure!(
                out.kind == 4,
                "expected shared memory, got handle type {}",
                out.kind
            );
            r.section = Some(section);
        }
        region.map(start, r.section.as_ref().unwrap(), 0, r.size, true)?;
        r.offset = Some(start);
        Ok(cache & 15)
    }

    pub(super) fn execute(&mut self, b: &mut [u8]) -> (Vec<u8>, Option<oneshot::Receiver<()>>) {
        let mut reply = b[..HEADER].to_vec();
        let mut rx = None;
        let result = self.dispatch(b, &mut reply).and_then(|code| {
            let flags = word(b, 4)? & (FENCE | RING);
            if flags & FENCE != 0 {
                let id = NEXT.fetch_add(1, Ordering::Relaxed);
                let fence = Fence {
                    flags,
                    id,
                    ctx: word(b, 16)?,
                    ring: b[20],
                };
                let (tx, wait) = oneshot::channel();
                WAITERS.lock().unwrap().insert(id, tx);
                // SAFETY: the callback can run inline or on a renderer thread.
                // Gfxstream copies the fence values before returning.
                if let Err(err) = check(unsafe { stream_renderer_create_fence(&fence) }) {
                    WAITERS.lock().unwrap().remove(&id);
                    return Err(err);
                }
                rx = Some(wait);
            }
            Ok(code)
        });
        let code = result.unwrap_or_else(|err| {
            tracing::warn!(opcode = word(b,0).unwrap_or_default(), %err, "virtio-gpu request failed");
            reply.truncate(HEADER);
            ERROR
        });
        reply[..4].copy_from_slice(&code.to_le_bytes());
        (reply, rx)
    }

    fn dispatch(&mut self, b: &mut [u8], reply: &mut Vec<u8>) -> Result<u32> {
        let op = word(b, 0)?;
        let ctx = word(b, 16)?;
        let args = &mut b[HEADER..];
        match op {
            0x100 => {
                reply.resize(HEADER + 16 * 24, 0);
                return Ok(0x1101);
            }
            0x108 => {
                ensure!(word(args, 0)? == 0, "unknown capset index");
                for v in [VULKAN, 0, self.caps.len() as u32, 0] {
                    reply.extend(v.to_le_bytes());
                }
                return Ok(0x1102);
            }
            0x109 => {
                ensure!(
                    word(args, 0)? == VULKAN && word(args, 4)? == 0,
                    "unsupported capset"
                );
                reply.extend(&self.caps);
                return Ok(0x1103);
            }
            0x200 => {
                let len = word(args, 0)?;
                let init = word(args, 4)?;
                ensure!(
                    ctx != 0 && !self.contexts.contains(&ctx) && self.contexts.len() < 256,
                    "invalid context"
                );
                ensure!(
                    len <= 64 && (init == VULKAN || init == 0),
                    "invalid context parameters"
                );
                let mut name = [0; 65];
                name[..len as usize].copy_from_slice(
                    args.get(8..8 + len as usize)
                        .context("short context name")?,
                );
                // SAFETY: bounded, terminated context name, copied synchronously.
                check(unsafe { stream_renderer_context_create(ctx, len, name.as_ptr(), init) })?;
                self.contexts.insert(ctx);
            }
            0x201 => {
                ensure!(self.contexts.remove(&ctx), "unknown context");
                // SAFETY: removed the live context.
                unsafe { stream_renderer_context_destroy(ctx) }
            }
            0x202 | 0x203 => {
                let id = word(args, 0)?;
                ensure!(
                    self.contexts.contains(&ctx) && self.resources.contains_key(&id),
                    "unknown attachment"
                );
                // SAFETY: both IDs are live and access is serialized.
                unsafe {
                    if op == 0x202 {
                        stream_renderer_ctx_attach_resource(ctx, id);
                    } else {
                        stream_renderer_ctx_detach_resource(ctx, id);
                    }
                }
            }
            0x207 => {
                let len = word(args, 0)?;
                ensure!(
                    self.contexts.contains(&ctx) && len >= 4 && len.is_multiple_of(4),
                    "invalid submission"
                );
                let data = args
                    .get_mut(8..8 + len as usize)
                    .context("truncated submission")?;
                let mut cmd = Command {
                    ctx,
                    len,
                    bytes: data.as_mut_ptr(),
                    count: 0,
                    fences: null(),
                };
                // SAFETY: the decoder consumes this private copy during submit.
                check(unsafe { stream_renderer_submit_cmd(&mut cmd) })?;
            }
            0x10c => {
                let id = word(args, 0)?;
                let blob = Blob {
                    mem: word(args, 4)?,
                    flags: word(args, 8)?,
                    id: wide(args, 16)?,
                    size: wide(args, 24)?,
                };
                ensure!(
                    self.contexts.contains(&ctx) && id != 0 && !self.resources.contains_key(&id),
                    "invalid blob identifiers"
                );
                ensure!(
                    blob.mem == 2 && word(args, 12)? == 0 && blob.flags & !7 == 0,
                    "only HOST3D blobs supported"
                );
                let size = blob.size as usize;
                ensure!(
                    (4096..=APERTURE).contains(&size) && size.is_multiple_of(4096),
                    "invalid blob size"
                );
                ensure!(
                    self.resources.len() < 4096
                        && self.resources.values().map(|r| r.size).sum::<usize>() + size <= 1 << 30,
                    "GPU resource limit"
                );
                // SAFETY: HOST3D uses no guest pages or caller-supplied handles.
                check(unsafe { stream_renderer_create_blob(ctx, id, &blob, null(), 0, null()) })?;
                self.resources.insert(
                    id,
                    Resource {
                        size,
                        section: None,
                        offset: None,
                        mappable: blob.flags & 1 != 0,
                    },
                );
            }
            0x208 => {
                let cache = self.map(word(args, 0)?, wide(args, 8)? as usize)?;
                reply.extend(cache.to_le_bytes());
                reply.extend([0; 4]);
                return Ok(0x1106);
            }
            0x209 => self.unmap(word(args, 0)?)?,
            0x102 => self.release(word(args, 0)?)?,
            _ => bail!("unsupported control command {op:#x}"),
        }
        Ok(OK)
    }
}

impl Drop for Renderer {
    fn drop(&mut self) {
        self.clear();
        // SAFETY: the single renderer lease covers teardown and all callbacks.
        unsafe { stream_renderer_teardown() }
        ACTIVE.store(false, Ordering::Release);
    }
}
