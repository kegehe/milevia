use std::{
    ffi::c_void,
    mem::MaybeUninit,
    ptr, slice,
    sync::{Arc, Mutex},
};

use reqwest::Response;
use windows::{
    core::{implement, Ref, HRESULT},
    Win32::{
        Foundation::{
            E_POINTER, STG_E_ACCESSDENIED, STG_E_INVALIDFUNCTION, STG_E_READFAULT,
            STG_E_WRITEFAULT, S_FALSE, S_OK,
        },
        System::Com::{
            ISequentialStream_Impl, IStream, IStream_Impl, LOCKTYPE, STATFLAG, STATSTG, STGC,
            STGM_READ, STGTY_STREAM, STREAM_SEEK, STREAM_SEEK_CUR, STREAM_SEEK_END,
            STREAM_SEEK_SET,
        },
    },
};

use super::DragState;

#[derive(Default)]
struct Cursor {
    position: u64,
    response: Option<Response>,
    pending: Vec<u8>,
    consumed: usize,
}

#[implement(IStream)]
struct RemoteStream {
    state: Arc<DragState>,
    index: usize,
    cursor: Mutex<Cursor>,
}

pub(super) fn new(state: Arc<DragState>, index: usize) -> IStream {
    RemoteStream {
        state,
        index,
        cursor: Mutex::new(Cursor::default()),
    }
    .into()
}

impl RemoteStream {
    fn read(&self, buffer: &mut [MaybeUninit<u8>]) -> windows::core::Result<usize> {
        let mut cursor = self.cursor.lock().map_err(|_| STG_E_READFAULT)?;
        if let Err(error) = self.state.can_read() {
            cursor.response = None;
            return Err(error);
        }
        let entry = &self.state.ready()?.entries[self.index];
        if buffer.is_empty() || cursor.position >= entry.size {
            return Ok(0);
        }
        let position = cursor.position;
        let result = tauri::async_runtime::block_on(self.state.closed.run_until_cancelled(async {
            if cursor.response.is_none() {
                cursor.response = Some(self.state.source.open_file(entry, cursor.position).await?);
            }
            let mut written = 0;
            while written < buffer.len() && cursor.position < entry.size {
                if cursor.consumed == cursor.pending.len() {
                    let bytes = cursor
                        .response
                        .as_mut()
                        .expect("response initialized")
                        .chunk()
                        .await
                        .map_err(|_| "文件传输中断，请重试。")?
                        .ok_or("文件传输不完整，请重试。")?;
                    cursor.pending.clear();
                    cursor.pending.extend_from_slice(&bytes);
                    cursor.consumed = 0;
                }
                let count = (buffer.len() - written).min(cursor.pending.len() - cursor.consumed);
                // The Shell can provide an uninitialized output buffer.
                unsafe {
                    ptr::copy_nonoverlapping(
                        cursor.pending[cursor.consumed..].as_ptr(),
                        buffer[written..].as_mut_ptr().cast(),
                        count,
                    );
                }
                cursor.consumed += count;
                cursor.position += count as u64;
                written += count;
            }
            if cursor.position == entry.size {
                cursor.response = None;
                cursor.pending.clear();
                cursor.consumed = 0;
            }
            Ok::<usize, String>(written)
        }));
        match result {
            Some(Ok(written)) if !self.state.closed.is_cancelled() => Ok(written),
            result => {
                // A failed Read reports zero bytes to COM. Retry from the same offset.
                *cursor = Cursor {
                    position,
                    ..Cursor::default()
                };
                self.state.can_read()?;
                if let Some(Err(error)) = result {
                    self.state.fail(error);
                }
                Err(STG_E_READFAULT.into())
            }
        }
    }
}

#[allow(non_snake_case)]
impl ISequentialStream_Impl for RemoteStream_Impl {
    fn Read(&self, output: *mut c_void, count: u32, read: *mut u32) -> HRESULT {
        if !read.is_null() {
            unsafe { read.write(0) };
        }
        if count == 0 {
            return S_OK;
        }
        if output.is_null() {
            return E_POINTER;
        }
        let buffer =
            unsafe { slice::from_raw_parts_mut(output.cast::<MaybeUninit<u8>>(), count as usize) };
        match self.read(buffer) {
            Ok(copied) => {
                if !read.is_null() {
                    unsafe { read.write(copied as u32) };
                }
                if copied == count as usize {
                    S_OK
                } else {
                    S_FALSE
                }
            }
            Err(error) => error.code(),
        }
    }

    fn Write(&self, _: *const c_void, _: u32, _: *mut u32) -> HRESULT {
        STG_E_ACCESSDENIED
    }
}

#[allow(non_snake_case)]
impl IStream_Impl for RemoteStream_Impl {
    fn Seek(
        &self,
        offset: i64,
        origin: STREAM_SEEK,
        result: *mut u64,
    ) -> windows::core::Result<()> {
        let entry = &self.state.ready()?.entries[self.index];
        let mut cursor = self.cursor.lock().map_err(|_| STG_E_READFAULT)?;
        let base = match origin {
            STREAM_SEEK_SET => 0,
            STREAM_SEEK_CUR => cursor.position,
            STREAM_SEEK_END => entry.size,
            _ => return Err(STG_E_INVALIDFUNCTION.into()),
        };
        let position = base
            .checked_add_signed(offset)
            .ok_or(STG_E_INVALIDFUNCTION)?;
        if position != cursor.position {
            *cursor = Cursor {
                position,
                ..Cursor::default()
            };
        }
        if !result.is_null() {
            unsafe { result.write(position) };
        }
        Ok(())
    }

    fn SetSize(&self, _: u64) -> windows::core::Result<()> {
        Err(STG_E_ACCESSDENIED.into())
    }

    fn CopyTo(
        &self,
        stream: Ref<'_, IStream>,
        count: u64,
        read: *mut u64,
        written: *mut u64,
    ) -> windows::core::Result<()> {
        let stream = stream.as_ref().ok_or(E_POINTER)?;
        let mut buffer = vec![MaybeUninit::<u8>::uninit(); 64 * 1024];
        let mut total_read = 0;
        let mut total_written = 0;
        let result = (|| {
            while total_read < count {
                let limit = (count - total_read).min(buffer.len() as u64) as usize;
                let copied = self.read(&mut buffer[..limit])?;
                if copied == 0 {
                    break;
                }
                total_read += copied as u64;
                let mut sent = 0;
                let status =
                    unsafe { stream.Write(buffer.as_ptr().cast(), copied as u32, Some(&mut sent)) };
                total_written += sent as u64;
                status.ok()?;
                if sent as usize != copied {
                    return Err(STG_E_WRITEFAULT.into());
                }
            }
            Ok(())
        })();
        unsafe {
            if !read.is_null() {
                read.write(total_read);
            }
            if !written.is_null() {
                written.write(total_written);
            }
        }
        result
    }

    fn Commit(&self, _: &STGC) -> windows::core::Result<()> {
        Ok(())
    }

    fn Revert(&self) -> windows::core::Result<()> {
        Err(STG_E_INVALIDFUNCTION.into())
    }

    fn LockRegion(&self, _: u64, _: u64, _: &LOCKTYPE) -> windows::core::Result<()> {
        Err(STG_E_INVALIDFUNCTION.into())
    }

    fn UnlockRegion(&self, _: u64, _: u64, _: u32) -> windows::core::Result<()> {
        Err(STG_E_INVALIDFUNCTION.into())
    }

    fn Stat(&self, result: *mut STATSTG, _: &STATFLAG) -> windows::core::Result<()> {
        if result.is_null() {
            return Err(E_POINTER.into());
        }
        let entry = &self.state.ready()?.entries[self.index];
        unsafe {
            ptr::write(
                result,
                STATSTG {
                    r#type: STGTY_STREAM.0 as u32,
                    cbSize: entry.size,
                    grfMode: STGM_READ,
                    ..Default::default()
                },
            )
        };
        Ok(())
    }

    fn Clone(&self) -> windows::core::Result<IStream> {
        let position = self.cursor.lock().map_err(|_| STG_E_READFAULT)?.position;
        Ok(RemoteStream {
            state: self.state.clone(),
            index: self.index,
            cursor: Mutex::new(Cursor {
                position,
                ..Cursor::default()
            }),
        }
        .into())
    }
}
