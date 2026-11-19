use std::{
    mem::{size_of, ManuallyDrop},
    os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle},
    ptr,
    sync::{
        atomic::{AtomicBool, AtomicI32, AtomicU8, Ordering},
        Arc, Mutex, OnceLock,
    },
};

use tokio::sync::{oneshot, Notify};
use tokio_util::sync::CancellationToken;
use windows::{
    core::{implement, Ref, BOOL, HRESULT, PCWSTR},
    Win32::{
        Foundation::{
            DATA_S_SAMEFORMATETC, DRAGDROP_S_CANCEL, DRAGDROP_S_DROP, DRAGDROP_S_USEDEFAULTCURSORS,
            DV_E_DVASPECT, DV_E_DVTARGETDEVICE, DV_E_FORMATETC, DV_E_LINDEX, DV_E_TYMED,
            ERROR_CANCELLED, ERROR_DISK_FULL, ERROR_HANDLE_DISK_FULL, E_ABORT, E_FAIL, E_NOTIMPL,
            E_OUTOFMEMORY, E_POINTER, HANDLE, OLE_E_ADVISENOTSUPPORTED, OLE_E_NOTRUNNING,
            STG_E_MEDIUMFULL, STG_E_READFAULT, S_OK, WAIT_FAILED, WAIT_OBJECT_0,
        },
        Storage::FileSystem::{FILE_ATTRIBUTE_DIRECTORY, FILE_ATTRIBUTE_NORMAL},
        System::{
            Com::{
                IAdviseSink, IBindCtx, IDataObject, IDataObject_Impl, IEnumFORMATETC,
                IEnumSTATDATA, DATADIR_GET, DVASPECT_CONTENT, FORMATETC, STGMEDIUM, STGMEDIUM_0,
                TYMED_HGLOBAL, TYMED_ISTREAM,
            },
            DataExchange::RegisterClipboardFormatW,
            Memory::{GlobalAlloc, GlobalLock, GlobalUnlock, GMEM_MOVEABLE},
            Ole::{
                DoDragDrop, IDropSource, IDropSource_Impl, OleInitialize, OleUninitialize,
                ReleaseStgMedium, DROPEFFECT, DROPEFFECT_COPY, DROPEFFECT_NONE,
            },
            SystemServices::{MK_LBUTTON, MODIFIERKEYS_FLAGS},
            Threading::{CreateEventW, SetEvent, INFINITE},
        },
        UI::{
            Input::KeyboardAndMouse::{GetAsyncKeyState, VK_ESCAPE, VK_LBUTTON, VK_RBUTTON},
            Shell::{
                IDataObjectAsyncCapability, IDataObjectAsyncCapability_Impl, SHCreateStdEnumFmtEtc,
                CFSTR_FILECONTENTS, CFSTR_FILEDESCRIPTORW, CFSTR_INDRAGLOOP,
                CFSTR_LOGICALPERFORMEDDROPEFFECT, CFSTR_PASTESUCCEEDED, CFSTR_PERFORMEDDROPEFFECT,
                CFSTR_PREFERREDDROPEFFECT, COPYENGINE_E_DISK_FULL, COPYENGINE_E_DISK_FULL_CLEAN,
                COPYENGINE_E_USER_CANCELLED, FD_ATTRIBUTES, FD_FILESIZE, FD_PROGRESSUI, FD_UNICODE,
                FILEDESCRIPTORW,
            },
            WindowsAndMessaging::{
                DispatchMessageW, GetSystemMetrics, MsgWaitForMultipleObjectsEx, PeekMessageW,
                PostQuitMessage, TranslateMessage, MSG, MWMO_INPUTAVAILABLE, PM_REMOVE,
                QS_ALLINPUT, SM_SWAPBUTTON, WM_KEYDOWN, WM_QUIT, WM_SYSKEYDOWN,
            },
        },
    },
};

use super::{DownloadPlan, DownloadSource};

mod stream;
#[cfg(test)]
mod tests;

struct DragState {
    source: Arc<DownloadSource>,
    plan: OnceLock<Result<DownloadPlan, String>>,
    plan_event: OwnedHandle,
    error: Mutex<Option<String>>,
    phase: AtomicU8,
    closed: CancellationToken,
    async_mode: AtomicBool,
    in_operation: AtomicBool,
    operation_result: AtomicI32,
    operation_ended: Notify,
}

#[repr(u8)]
enum DragPhase {
    Dragging,
    Released,
    Closed,
}

fn drag_cancelled(status: HRESULT) -> bool {
    matches!(
        status,
        DRAGDROP_S_CANCEL | E_ABORT | COPYENGINE_E_USER_CANCELLED
    ) || status == ERROR_CANCELLED.to_hresult()
}

struct SignalPlanOnDrop<'a>(&'a DragState);

impl Drop for SignalPlanOnDrop<'_> {
    fn drop(&mut self) {
        self.0.signal_plan();
    }
}

struct CloseDragOnDrop(Arc<DragState>);

impl Drop for CloseDragOnDrop {
    fn drop(&mut self) {
        self.0.close();
    }
}

impl DragState {
    fn is_phase(&self, phase: DragPhase) -> bool {
        self.phase.load(Ordering::Acquire) == phase as u8
    }

    fn close(&self) {
        self.phase.store(DragPhase::Closed as u8, Ordering::Release);
        self.closed.cancel();
        self.signal_plan();
    }

    fn can_read(&self) -> windows::core::Result<()> {
        if self.is_phase(DragPhase::Released) {
            Ok(())
        } else {
            Err(OLE_E_NOTRUNNING.into())
        }
    }

    fn plan_handle(&self) -> HANDLE {
        HANDLE(self.plan_event.as_raw_handle())
    }

    fn signal_plan(&self) {
        // The event is owned by the state and remains valid through this call.
        let _ = unsafe { SetEvent(self.plan_handle()) };
    }

    async fn prepare(&self) {
        let _signal = SignalPlanOnDrop(self);
        let result = async {
            let plan = self.source.plan().await?;
            if !super::valid_name(&plan.name) {
                return Err(
                    "文件名无法原样拖到 Windows，请用「下载到本机」选择新的文件名。".into(),
                );
            }
            let root_length = plan.name.encode_utf16().count();
            for entry in &plan.entries {
                let length = root_length
                    + if entry.path.is_empty() {
                        0
                    } else {
                        1 + entry.path.encode_utf16().count()
                    };
                if length >= 260 {
                    return Err(
                        "文件夹包含超过 Windows 拖放长度限制的路径，请用「下载到本机」保存。"
                            .into(),
                    );
                }
            }
            Ok(plan)
        }
        .await;
        let _ = self.plan.set(result);
    }

    fn ready(&self) -> windows::core::Result<&DownloadPlan> {
        if self.is_phase(DragPhase::Closed) {
            return Err(OLE_E_NOTRUNNING.into());
        }
        if self.plan.get().is_none() {
            self.wait_for_plan()?;
        }
        if self.is_phase(DragPhase::Closed) {
            return Err(OLE_E_NOTRUNNING.into());
        }
        self.plan
            .get()
            .ok_or(STG_E_READFAULT)?
            .as_ref()
            .map_err(|message| {
                self.fail(message.clone());
                STG_E_READFAULT.into()
            })
    }

    fn wait_for_plan(&self) -> windows::core::Result<()> {
        let event = [self.plan_handle()];
        // OLE can ask for descriptors on the window thread.
        loop {
            let wait = unsafe {
                MsgWaitForMultipleObjectsEx(
                    Some(&event),
                    INFINITE,
                    QS_ALLINPUT,
                    MWMO_INPUTAVAILABLE,
                )
            };
            if wait == WAIT_OBJECT_0 {
                return Ok(());
            }
            if wait == WAIT_FAILED {
                return Err(windows::core::Error::from_win32());
            }
            let mut message = MSG::default();
            if unsafe { PeekMessageW(&mut message, None, 0, 0, PM_REMOVE) }.as_bool() {
                if message.message == WM_QUIT {
                    unsafe { PostQuitMessage(message.wParam.0 as i32) };
                    self.close();
                    return Err(E_ABORT.into());
                }
                if self.is_phase(DragPhase::Dragging)
                    && matches!(message.message, WM_KEYDOWN | WM_SYSKEYDOWN)
                    && message.wParam.0 == usize::from(VK_ESCAPE.0)
                {
                    self.close();
                    return Err(E_ABORT.into());
                }
                unsafe {
                    let _ = TranslateMessage(&message);
                    DispatchMessageW(&message);
                }
            }
        }
    }

    fn fail(&self, message: String) {
        if let Ok(mut error) = self.error.lock() {
            error.get_or_insert(message);
        }
    }

    fn source_error(&self) -> Option<String> {
        self.error.lock().ok().and_then(|error| error.clone())
    }

    fn transfer_error(&self) -> Option<String> {
        let result = HRESULT(self.operation_result.load(Ordering::Acquire));
        if result.is_ok() || drag_cancelled(result) {
            return None;
        }
        if matches!(
            result,
            COPYENGINE_E_DISK_FULL | COPYENGINE_E_DISK_FULL_CLEAN | STG_E_MEDIUMFULL
        ) || result == ERROR_DISK_FULL.to_hresult()
            || result == ERROR_HANDLE_DISK_FULL.to_hresult()
        {
            return Some("目标位置空间不足，无法完成拖出下载。".into());
        }
        if matches!(result, STG_E_READFAULT | E_FAIL) {
            if let Some(error) = self.source_error() {
                return Some(error);
            }
        }
        Some(format!(
            "接收程序未能完成复制：{}",
            windows::core::Error::from_hresult(result)
        ))
    }

    fn finish_operation(&self, result: HRESULT) {
        self.operation_result.store(result.0, Ordering::Release);
        self.close();
        self.in_operation.store(false, Ordering::Release);
        self.operation_ended.notify_one();
    }
}

struct Formats {
    descriptors: u16,
    contents: u16,
    in_drag_loop: u16,
    preferred: u16,
    feedback: [u16; 3],
}

impl Formats {
    fn new() -> Result<Self, String> {
        fn register(name: windows::core::PCWSTR) -> Result<u16, String> {
            match unsafe { RegisterClipboardFormatW(name) } {
                0 => Err("无法注册 Windows 拖放格式。".into()),
                format => Ok(format as u16),
            }
        }
        Ok(Self {
            descriptors: register(CFSTR_FILEDESCRIPTORW)?,
            contents: register(CFSTR_FILECONTENTS)?,
            in_drag_loop: register(CFSTR_INDRAGLOOP)?,
            preferred: register(CFSTR_PREFERREDDROPEFFECT)?,
            feedback: [
                register(CFSTR_PERFORMEDDROPEFFECT)?,
                register(CFSTR_LOGICALPERFORMEDDROPEFFECT)?,
                register(CFSTR_PASTESUCCEEDED)?,
            ],
        })
    }

    fn supported(&self) -> [FORMATETC; 4] {
        [
            format(self.descriptors, TYMED_HGLOBAL.0 as u32, -1),
            format(self.contents, TYMED_ISTREAM.0 as u32, 0),
            format(self.in_drag_loop, TYMED_HGLOBAL.0 as u32, -1),
            format(self.preferred, TYMED_HGLOBAL.0 as u32, -1),
        ]
    }
}

fn format(id: u16, medium: u32, index: i32) -> FORMATETC {
    FORMATETC {
        cfFormat: id,
        ptd: ptr::null_mut(),
        dwAspect: DVASPECT_CONTENT.0,
        lindex: index,
        tymed: medium,
    }
}

fn global_medium(size: usize, fill: impl FnOnce(*mut u8)) -> windows::core::Result<STGMEDIUM> {
    unsafe {
        let handle = GlobalAlloc(GMEM_MOVEABLE, size)?;
        let pointer = GlobalLock(handle).cast::<u8>();
        if pointer.is_null() {
            let _ = windows::Win32::Foundation::GlobalFree(Some(handle));
            return Err(E_OUTOFMEMORY.into());
        }
        fill(pointer);
        let _ = GlobalUnlock(handle);
        Ok(STGMEDIUM {
            tymed: TYMED_HGLOBAL.0 as u32,
            u: STGMEDIUM_0 { hGlobal: handle },
            ..Default::default()
        })
    }
}

fn descriptors(plan: &DownloadPlan) -> windows::core::Result<STGMEDIUM> {
    global_medium(
        size_of::<u32>() + size_of::<FILEDESCRIPTORW>() * plan.entries.len(),
        |pointer| unsafe {
            pointer
                .cast::<u32>()
                .write_unaligned(plan.entries.len() as u32);
            let output = pointer.add(size_of::<u32>()).cast::<FILEDESCRIPTORW>();
            for (index, item) in plan.entries.iter().enumerate() {
                let name = if item.path.is_empty() {
                    plan.name.clone()
                } else {
                    format!("{}\\{}", plan.name, item.path.replace('/', "\\"))
                };
                let mut wide = [0; 260];
                for (target, value) in wide.iter_mut().zip(name.encode_utf16()) {
                    *target = value;
                }
                let mut descriptor = FILEDESCRIPTORW {
                    dwFlags: (FD_UNICODE.0 | FD_ATTRIBUTES.0 | FD_PROGRESSUI.0) as u32,
                    dwFileAttributes: if item.is_dir {
                        FILE_ATTRIBUTE_DIRECTORY.0
                    } else {
                        FILE_ATTRIBUTE_NORMAL.0
                    },
                    cFileName: wide,
                    ..Default::default()
                };
                if !item.is_dir {
                    descriptor.dwFlags |= FD_FILESIZE.0 as u32;
                    descriptor.nFileSizeHigh = (item.size >> 32) as u32;
                    descriptor.nFileSizeLow = item.size as u32;
                }
                output.add(index).write_unaligned(descriptor);
            }
        },
    )
}

#[implement(IDataObject, IDataObjectAsyncCapability)]
struct VirtualFiles {
    state: Arc<DragState>,
    formats: Formats,
}

impl Drop for VirtualFiles {
    fn drop(&mut self) {
        // An asynchronous target can release its last reference without
        // reporting EndOperation, for example when its process closes.
        if self.state.in_operation.load(Ordering::Acquire) {
            self.state
                .fail("接收程序提前结束了拖放，下载已停止。".into());
            self.state.finish_operation(E_FAIL);
        }
    }
}

#[allow(non_snake_case)]
impl IDataObject_Impl for VirtualFiles_Impl {
    fn GetData(&self, requested: *const FORMATETC) -> windows::core::Result<STGMEDIUM> {
        self.QueryGetData(requested).ok()?;
        let requested = unsafe { &*requested };
        if requested.cfFormat == self.formats.in_drag_loop
            || requested.cfFormat == self.formats.preferred
        {
            let value = if requested.cfFormat == self.formats.preferred {
                DROPEFFECT_COPY.0
            } else {
                u32::from(self.state.is_phase(DragPhase::Dragging))
            };
            return global_medium(size_of::<u32>(), |pointer| unsafe {
                pointer.cast::<u32>().write_unaligned(value)
            });
        }
        if requested.cfFormat == self.formats.descriptors {
            if self.state.is_phase(DragPhase::Closed) {
                return Err(OLE_E_NOTRUNNING.into());
            }
            return descriptors(self.state.ready()?);
        }
        self.state.can_read()?;
        let plan = self.state.ready()?;
        let index = requested.lindex.max(0) as usize;
        let item = plan.entries.get(index).ok_or(DV_E_LINDEX)?;
        if item.is_dir {
            return Err(DV_E_LINDEX.into());
        }
        // Shell can create an empty file without calling Read on its IStream.
        // Check that the source still exists and is empty when handing it over.
        if item.size == 0 {
            let response = tauri::async_runtime::block_on(
                self.state
                    .closed
                    .run_until_cancelled(self.state.source.open_file(item, 0)),
            )
            .ok_or(OLE_E_NOTRUNNING)?;
            self.state.can_read()?;
            if let Err(error) = response {
                self.state.fail(error);
                return Err(STG_E_READFAULT.into());
            }
        }
        let stream = stream::new(self.state.clone(), index);
        Ok(STGMEDIUM {
            tymed: TYMED_ISTREAM.0 as u32,
            u: STGMEDIUM_0 {
                pstm: ManuallyDrop::new(Some(stream)),
            },
            ..Default::default()
        })
    }

    fn GetDataHere(&self, _: *const FORMATETC, _: *mut STGMEDIUM) -> windows::core::Result<()> {
        Err(DV_E_TYMED.into())
    }

    fn QueryGetData(&self, requested: *const FORMATETC) -> HRESULT {
        let Some(requested) = (unsafe { requested.as_ref() }) else {
            return E_POINTER;
        };
        if requested.dwAspect != DVASPECT_CONTENT.0 {
            return DV_E_DVASPECT;
        }
        if !requested.ptd.is_null() {
            return DV_E_DVTARGETDEVICE;
        }
        let Some(supported) = self
            .formats
            .supported()
            .into_iter()
            .find(|format| format.cfFormat == requested.cfFormat)
        else {
            return DV_E_FORMATETC;
        };
        if requested.tymed & supported.tymed == 0 {
            return DV_E_TYMED;
        }
        if requested.lindex < -1 || (supported.lindex == -1 && requested.lindex != -1) {
            return DV_E_LINDEX;
        }
        S_OK
    }

    fn GetCanonicalFormatEtc(&self, _: *const FORMATETC, output: *mut FORMATETC) -> HRESULT {
        let Some(output) = (unsafe { output.as_mut() }) else {
            return E_POINTER;
        };
        output.ptd = ptr::null_mut();
        DATA_S_SAMEFORMATETC
    }

    fn SetData(
        &self,
        format: *const FORMATETC,
        medium: *const STGMEDIUM,
        release: BOOL,
    ) -> windows::core::Result<()> {
        let format = unsafe { format.as_ref() }.ok_or(E_POINTER)?;
        if medium.is_null() {
            return Err(E_POINTER.into());
        }
        if !self.formats.feedback.contains(&format.cfFormat) {
            return Err(DV_E_FORMATETC.into());
        }
        if release.as_bool() {
            unsafe { ReleaseStgMedium(medium.cast_mut()) };
        }
        Ok(())
    }

    fn EnumFormatEtc(&self, direction: u32) -> windows::core::Result<IEnumFORMATETC> {
        if direction != DATADIR_GET.0 as u32 {
            return Err(E_NOTIMPL.into());
        }
        unsafe { SHCreateStdEnumFmtEtc(&self.formats.supported()) }
    }

    fn DAdvise(
        &self,
        _: *const FORMATETC,
        _: u32,
        _: Ref<'_, IAdviseSink>,
    ) -> windows::core::Result<u32> {
        Err(OLE_E_ADVISENOTSUPPORTED.into())
    }

    fn DUnadvise(&self, _: u32) -> windows::core::Result<()> {
        Err(OLE_E_ADVISENOTSUPPORTED.into())
    }

    fn EnumDAdvise(&self) -> windows::core::Result<IEnumSTATDATA> {
        Err(OLE_E_ADVISENOTSUPPORTED.into())
    }
}

#[allow(non_snake_case)]
impl IDataObjectAsyncCapability_Impl for VirtualFiles_Impl {
    fn SetAsyncMode(&self, enabled: BOOL) -> windows::core::Result<()> {
        self.state
            .async_mode
            .store(enabled.as_bool(), Ordering::Release);
        Ok(())
    }

    fn GetAsyncMode(&self) -> windows::core::Result<BOOL> {
        Ok(self.state.async_mode.load(Ordering::Acquire).into())
    }

    fn StartOperation(&self, _: Ref<'_, IBindCtx>) -> windows::core::Result<()> {
        self.state.in_operation.store(true, Ordering::Release);
        Ok(())
    }

    fn InOperation(&self) -> windows::core::Result<BOOL> {
        Ok(self.state.in_operation.load(Ordering::Acquire).into())
    }

    fn EndOperation(
        &self,
        result: HRESULT,
        _: Ref<'_, IBindCtx>,
        _: u32,
    ) -> windows::core::Result<()> {
        self.state.finish_operation(result);
        Ok(())
    }
}

#[implement(IDropSource)]
struct DropSource(Arc<DragState>);

#[allow(non_snake_case)]
impl IDropSource_Impl for DropSource_Impl {
    fn QueryContinueDrag(&self, escape: BOOL, keys: MODIFIERKEYS_FLAGS) -> HRESULT {
        if escape.as_bool() || self.0.is_phase(DragPhase::Closed) {
            self.0.close();
            return DRAGDROP_S_CANCEL;
        }
        if !keys.contains(MK_LBUTTON) {
            if self
                .0
                .phase
                .compare_exchange(
                    DragPhase::Dragging as u8,
                    DragPhase::Released as u8,
                    Ordering::AcqRel,
                    Ordering::Acquire,
                )
                .is_err()
            {
                return DRAGDROP_S_CANCEL;
            }
            return DRAGDROP_S_DROP;
        }
        S_OK
    }

    fn GiveFeedback(&self, _: DROPEFFECT) -> HRESULT {
        DRAGDROP_S_USEDEFAULTCURSORS
    }
}

struct OleApartment;

impl OleApartment {
    fn initialize() -> Result<Self, String> {
        unsafe { OleInitialize(None) }.map_err(|err| format!("无法启动 Windows 拖放：{err}"))?;
        Ok(Self)
    }
}

impl Drop for OleApartment {
    fn drop(&mut self) {
        unsafe { OleUninitialize() }
    }
}

static NATIVE_DRAG_ACTIVE: AtomicBool = AtomicBool::new(false);

struct NativeDragGuard;

impl Drop for NativeDragGuard {
    fn drop(&mut self) {
        NATIVE_DRAG_ACTIVE.store(false, Ordering::Release);
    }
}

fn run_drag(state: Arc<DragState>) -> Result<bool, String> {
    if state.is_phase(DragPhase::Closed) {
        return Ok(false);
    }
    // GetAsyncKeyState uses physical buttons, while the OLE drag uses the logical primary button.
    let primary = if unsafe { GetSystemMetrics(SM_SWAPBUTTON) } == 0 {
        VK_LBUTTON
    } else {
        VK_RBUTTON
    };
    if unsafe { GetAsyncKeyState(primary.0 as i32) } >= 0 {
        return Ok(false);
    }
    if NATIVE_DRAG_ACTIVE.swap(true, Ordering::AcqRel) {
        return Err("正在进行另一项 Windows 拖放。".into());
    }
    let _drag = NativeDragGuard;
    // Shell targets can keep reading after DoDragDrop returns.
    thread_local! {
        static APARTMENT: Result<OleApartment, String> = OleApartment::initialize();
    }
    APARTMENT.with(|apartment| apartment.as_ref().map(|_| ()).map_err(Clone::clone))?;
    let source: IDropSource = DropSource(state.clone()).into();
    let files: IDataObject = VirtualFiles {
        state: state.clone(),
        formats: Formats::new()?,
    }
    .into();
    let mut effect = DROPEFFECT_NONE;
    let result = unsafe { DoDragDrop(&files, &source, DROPEFFECT_COPY, &mut effect) };
    if drag_cancelled(result) {
        return Ok(false);
    }
    let accepted = effect.contains(DROPEFFECT_COPY) || state.in_operation.load(Ordering::Acquire);
    if !accepted || result.is_err() {
        let operation_result = HRESULT(state.operation_result.load(Ordering::Acquire));
        if operation_result.is_err() {
            return state.transfer_error().map_or(Ok(false), Err);
        }
        if let Some(error) = state.source_error() {
            return Err(error);
        }
    }
    result
        .ok()
        .map_err(|err| format!("Windows 拖放失败：{err}"))?;
    Ok(accepted)
}

impl DragState {
    fn new(source: Arc<DownloadSource>) -> Result<Self, String> {
        let event = unsafe { CreateEventW(None, true, false, PCWSTR::null()) }
            .map_err(|error| format!("无法初始化 Windows 拖放：{error}"))?;
        let plan_event = unsafe { OwnedHandle::from_raw_handle(event.0) };
        Ok(Self {
            source,
            plan: OnceLock::new(),
            plan_event,
            error: Mutex::new(None),
            phase: AtomicU8::new(DragPhase::Dragging as u8),
            closed: CancellationToken::new(),
            async_mode: AtomicBool::new(true),
            in_operation: AtomicBool::new(false),
            operation_result: AtomicI32::new(S_OK.0),
            operation_ended: Notify::new(),
        })
    }
}

pub(super) async fn start(
    window: tauri::WebviewWindow,
    source: Arc<DownloadSource>,
    gesture_ended: tauri::ipc::Channel<()>,
) -> Result<(), String> {
    let state = Arc::new(DragState::new(source)?);
    let _close_on_exit = CloseDragOnDrop(state.clone());
    let pending = state.clone();
    tauri::async_runtime::spawn(async move {
        let closed = pending.closed.clone();
        let _ = closed.run_until_cancelled(pending.prepare()).await;
    });
    let (done, result) = oneshot::channel();
    let native_state = state.clone();
    if window
        .run_on_main_thread(move || {
            let outcome = run_drag(native_state.clone());
            if !matches!(&outcome, Ok(true)) {
                native_state.close();
            }
            let _ = done.send(outcome);
        })
        .is_err()
    {
        return Err("无法启动桌面拖放。".into());
    }
    let result = result
        .await
        .unwrap_or_else(|_| Err("桌面拖放已中断。".into()));
    let _ = gesture_ended.send(());
    let accepted = matches!(&result, Ok(true));
    if accepted && state.in_operation.load(Ordering::Acquire) {
        state.operation_ended.notified().await;
    }
    if result? {
        if let Some(error) = state.transfer_error() {
            return Err(error);
        }
    }
    Ok(())
}
