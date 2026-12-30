use std::{
    collections::{HashMap, VecDeque},
    ffi::c_void,
    sync::{Arc, Condvar, Mutex, OnceLock, Weak},
    thread,
    time::{Duration, Instant},
};

use base64::{engine::general_purpose::STANDARD, Engine};
use serde::Serialize;
use tokio_util::sync::CancellationToken;
use windows::{
    core::{Interface, PWSTR},
    Win32::{
        Foundation::{CloseHandle, ERROR_SUCCESS, FILETIME, HWND, RECT},
        Graphics::Dwm::{DwmGetWindowAttribute, DWMWA_EXTENDED_FRAME_BOUNDS},
        Storage::Packaging::Appx::GetPackageFamilyName,
        System::{
            Com::{
                CoCreateInstance, CoDecrementMTAUsage, CoIncrementMTAUsage, CoInitializeEx,
                CoUninitialize, CLSCTX_INPROC_SERVER, COINIT_MULTITHREADED, CO_MTA_USAGE_COOKIE,
            },
            Ole::{
                SafeArrayAccessData, SafeArrayDestroy, SafeArrayGetDim, SafeArrayGetLBound,
                SafeArrayGetUBound, SafeArrayUnaccessData,
            },
            RemoteDesktop::{
                WTSActive, WTSConnectState, WTSFreeMemory, WTSQuerySessionInformationW,
                WTS_CONNECTSTATE_CLASS, WTS_CURRENT_SESSION,
            },
            StationsAndDesktops::{
                CloseDesktop, GetUserObjectInformationW, OpenInputDesktop, DESKTOP_READOBJECTS,
                UOI_NAME,
            },
            Threading::{
                GetCurrentProcessId, GetProcessTimes, OpenProcess, QueryFullProcessImageNameW,
                PROCESS_NAME_WIN32, PROCESS_QUERY_LIMITED_INFORMATION,
            },
        },
        UI::{
            Accessibility::*,
            WindowsAndMessaging::{
                DispatchMessageW, GetForegroundWindow, GetMessageW, GetWindowRect,
                GetWindowThreadProcessId, IsIconic, IsWindowVisible, SetForegroundWindow,
                CHILDID_SELF, EVENT_OBJECT_DESTROY, MSG, OBJID_WINDOW, WINEVENT_OUTOFCONTEXT,
            },
        },
    },
};
use windows_capture::{
    capture::{Context, GraphicsCaptureApiHandler},
    frame::Frame,
    graphics_capture_api::{GraphicsCaptureApi, InternalCaptureControl},
    settings::*,
    window::Window,
    GraphicsCaptureItem,
};

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Target {
    pub id: String,
    pub title: String,
    #[serde(skip)]
    handle: usize,
    #[serde(skip)]
    pid: u32,
    #[serde(skip)]
    created: u64,
    #[serde(skip)]
    binding: Arc<WindowBinding>,
}

struct WindowBinding {
    item: GraphicsCaptureItem,
    closed: Arc<CancellationToken>,
    _mta: Arc<MtaLease>,
}

static WINDOW_LIFETIMES: Mutex<Vec<(usize, Weak<CancellationToken>)>> = Mutex::new(Vec::new());

unsafe extern "system" fn window_destroyed(
    _: HWINEVENTHOOK,
    _: u32,
    hwnd: HWND,
    object: i32,
    child: i32,
    _: u32,
    _: u32,
) {
    if hwnd.0.is_null() || object != OBJID_WINDOW.0 || child != CHILDID_SELF as i32 {
        return;
    }
    // Out-of-context events arrive on the watcher thread. Never call back into
    // the window or COM here: the old HWND is already invalid.
    if let Ok(mut lifetimes) = WINDOW_LIFETIMES.lock() {
        lifetimes.retain(|(handle, weak)| {
            let Some(closed) = weak.upgrade() else {
                return false;
            };
            if *handle != hwnd.0 as usize {
                return true;
            }
            closed.cancel();
            false
        });
    }
}

fn watch_window_lifetimes() -> Result<(), String> {
    static WATCHER: OnceLock<Result<(), String>> = OnceLock::new();
    WATCHER
        .get_or_init(|| {
            let (ready, started) = std::sync::mpsc::sync_channel(1);
            thread::Builder::new()
                .name("milevia-window-lifetime".into())
                .spawn(move || unsafe {
                    let hook = SetWinEventHook(
                        EVENT_OBJECT_DESTROY,
                        EVENT_OBJECT_DESTROY,
                        None,
                        Some(window_destroyed),
                        0,
                        0,
                        WINEVENT_OUTOFCONTEXT,
                    );
                    let active = !hook.0.is_null();
                    if ready.send(active).is_ok() && active {
                        let mut message = MSG::default();
                        while GetMessageW(&mut message, None, 0, 0).0 > 0 {
                            DispatchMessageW(&message);
                        }
                    }
                    if active {
                        let _ = UnhookWinEvent(hook);
                    }
                })
                .map_err(|error| error.to_string())?;
            if started.recv_timeout(Duration::from_secs(2)).ok() == Some(true) {
                Ok(())
            } else {
                Err("无法监测目标窗口的关闭事件".into())
            }
        })
        .clone()
}

// Windows permits releasing this opaque cookie on any thread. Keep the MTA
// alive until every item created during this scan has been dropped.
struct MtaLease(usize);

impl Drop for MtaLease {
    fn drop(&mut self) {
        let _ = unsafe { CoDecrementMTAUsage(CO_MTA_USAGE_COOKIE(self.0 as *mut c_void)) };
    }
}

struct BoundCapture(GraphicsCaptureItem, Window);

impl From<BoundCapture> for GraphicsCaptureItemType {
    fn from(capture: BoundCapture) -> Self {
        Self::Window((capture.0, capture.1))
    }
}

impl Target {
    fn hwnd(&self) -> HWND {
        HWND(self.handle as *mut c_void)
    }

    pub fn validate(&self) -> Result<(), String> {
        let active = identity(self.hwnd());
        if self.binding.closed.is_cancelled()
            || !interactive_desktop()
            || active != Some((self.pid, self.created))
            || unsafe { !IsWindowVisible(self.hwnd()).as_bool() || IsIconic(self.hwnd()).as_bool() }
            || self.binding.closed.is_cancelled()
        {
            return Err("目标窗口已关闭、最小化或桌面不可用，请重新选窗".into());
        }
        Ok(())
    }

    pub fn foreground(&self) -> bool {
        unsafe { GetForegroundWindow() == self.hwnd() }
    }

    pub fn focus(&self) -> Result<(), String> {
        self.validate()?;
        if !self.foreground() {
            unsafe {
                let _ = SetForegroundWindow(self.hwnd());
            }
        }
        if !self.foreground() {
            return Err("请将目标窗口切到前台，再用快捷键确认".into());
        }
        Ok(())
    }

    pub fn rect(&self) -> Result<[i32; 4], String> {
        self.validate()?;
        let mut bounds = RECT::default();
        unsafe {
            if DwmGetWindowAttribute(
                self.hwnd(),
                DWMWA_EXTENDED_FRAME_BOUNDS,
                (&mut bounds as *mut RECT).cast(),
                std::mem::size_of::<RECT>() as u32,
            )
            .is_err()
            {
                GetWindowRect(self.hwnd(), &mut bounds).map_err(|e| e.to_string())?;
            }
        }
        Ok([bounds.left, bounds.top, bounds.right, bounds.bottom])
    }
}

fn identity(hwnd: HWND) -> Option<(u32, u64)> {
    if hwnd.0.is_null() {
        return None;
    }
    unsafe {
        let mut pid = 0;
        GetWindowThreadProcessId(hwnd, Some(&mut pid));
        if pid == 0 || pid == GetCurrentProcessId() {
            return None;
        }
        let handle = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid).ok()?;
        let (mut created, mut exited, mut kernel, mut user) = Default::default();
        let times = GetProcessTimes(handle, &mut created, &mut exited, &mut kernel, &mut user);
        let _ = windows::Win32::Foundation::CloseHandle(handle);
        times.ok()?;
        let created: FILETIME = created;
        Some((
            pid,
            u64::from(created.dwHighDateTime) << 32 | u64::from(created.dwLowDateTime),
        ))
    }
}

pub fn interactive_desktop() -> bool {
    unsafe {
        let mut info = PWSTR::null();
        let mut size = 0;
        if WTSQuerySessionInformationW(
            None,
            WTS_CURRENT_SESSION,
            WTSConnectState,
            &mut info,
            &mut size,
        )
        .is_err()
            || info.is_null()
        {
            return false;
        }
        let active = size as usize >= std::mem::size_of::<WTS_CONNECTSTATE_CLASS>()
            && info.0.cast::<WTS_CONNECTSTATE_CLASS>().read_unaligned() == WTSActive;
        WTSFreeMemory(info.0.cast());
        if !active {
            return false;
        }
        let Ok(desktop) = OpenInputDesktop(Default::default(), false, DESKTOP_READOBJECTS) else {
            return false;
        };
        let mut name = [0u16; 64];
        let result = GetUserObjectInformationW(
            windows::Win32::Foundation::HANDLE(desktop.0),
            UOI_NAME,
            Some(name.as_mut_ptr().cast()),
            (name.len() * 2) as u32,
            None,
        );
        let _ = CloseDesktop(desktop);
        result.is_ok() && String::from_utf16_lossy(&name).trim_end_matches('\0') == "Default"
    }
}

pub fn windows() -> Result<Vec<Target>, String> {
    if !interactive_desktop() {
        return Err("当前 Windows 交互桌面不可用".into());
    }
    watch_window_lifetimes()?;
    unsafe { CoInitializeEx(None, COINIT_MULTITHREADED) }
        .ok()
        .map_err(|e| e.to_string())?;
    let _com = Com;
    let mta = Arc::new(MtaLease(
        unsafe { CoIncrementMTAUsage() }
            .map_err(|e| e.to_string())?
            .0 as usize,
    ));
    Ok(Window::enumerate()
        .map_err(|e| e.to_string())?
        .into_iter()
        .filter_map(|window| {
            let hwnd = HWND(window.as_raw_hwnd());
            let (pid, created) = identity(hwnd)?;
            if unsafe { IsIconic(hwnd).as_bool() } {
                return None;
            }
            let closed = Arc::new(CancellationToken::new());
            {
                let mut lifetimes = WINDOW_LIFETIMES.lock().ok()?;
                lifetimes.retain(|(_, token)| token.strong_count() > 0);
                lifetimes.push((hwnd.0 as usize, Arc::downgrade(&closed)));
            }
            // Bind the capture item once, while listing the actual window. Reusing
            // the numeric HWND later could instead open a replacement window.
            let GraphicsCaptureItemType::Window((item, window)) = window.try_into().ok()? else {
                return None;
            };
            let binding = Arc::new(WindowBinding {
                item,
                closed,
                _mta: mta.clone(),
            });
            let title = window.title().ok()?;
            if title.trim().is_empty() {
                return None;
            }
            Some(Target {
                id: uuid::Uuid::new_v4().simple().to_string(),
                title,
                handle: hwnd.0 as usize,
                pid,
                created,
                binding,
            })
        })
        .collect())
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Control {
    pub name: String,
    pub bounds: [i32; 4],
    pub actions: Vec<&'static str>,
    #[serde(skip)]
    automation_id: String,
    #[serde(skip)]
    class: String,
    #[serde(skip)]
    role: i32,
    #[serde(skip)]
    process: u32,
    #[serde(skip)]
    runtime_id: Vec<i32>,
}

#[derive(Clone, Copy, Eq, PartialEq)]
enum AppKind {
    Calculator,
    Notepad,
    Other,
}

fn app_kind(pid: u32) -> AppKind {
    unsafe {
        let Ok(process) = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid) else {
            return AppKind::Other;
        };
        let mut package = [0u16; 128];
        let mut length = package.len() as u32;
        let package_result =
            GetPackageFamilyName(process, &mut length, Some(PWSTR(package.as_mut_ptr())));
        let kind = if package_result == ERROR_SUCCESS {
            let family = String::from_utf16_lossy(&package);
            match family.trim_end_matches('\0') {
                "Microsoft.WindowsCalculator_8wekyb3d8bbwe" => AppKind::Calculator,
                "Microsoft.WindowsNotepad_8wekyb3d8bbwe" => AppKind::Notepad,
                _ => AppKind::Other,
            }
        } else {
            let mut path = [0u16; 1024];
            let mut length = path.len() as u32;
            if QueryFullProcessImageNameW(
                process,
                PROCESS_NAME_WIN32,
                PWSTR(path.as_mut_ptr()),
                &mut length,
            )
            .is_ok()
                && std::env::var("SystemRoot").is_ok_and(|root| {
                    let executable = String::from_utf16_lossy(&path[..length as usize]);
                    executable.eq_ignore_ascii_case(&format!("{root}\\System32\\notepad.exe"))
                        || executable.eq_ignore_ascii_case(&format!("{root}\\notepad.exe"))
                })
            {
                AppKind::Notepad
            } else {
                AppKind::Other
            }
        };
        let _ = CloseHandle(process);
        kind
    }
}

struct Com;
impl Drop for Com {
    fn drop(&mut self) {
        unsafe { CoUninitialize() }
    }
}

fn with_controls<T>(
    target: &Target,
    callback: impl FnOnce(Vec<(Control, IUIAutomationElement)>) -> Result<T, String>,
) -> Result<T, String> {
    target.validate()?;
    unsafe {
        CoInitializeEx(None, COINIT_MULTITHREADED)
            .ok()
            .map_err(|e| e.to_string())?;
        let _com = Com;
        let automation: IUIAutomation =
            CoCreateInstance(&CUIAutomation, None, CLSCTX_INPROC_SERVER)
                .map_err(|e| e.to_string())?;
        if let Ok(settings) = automation.cast::<IUIAutomation2>() {
            let _ = settings.SetConnectionTimeout(300);
            let _ = settings.SetTransactionTimeout(300);
        }
        let window = automation
            .ElementFromHandle(target.hwnd())
            .map_err(|e| e.to_string())?;
        let walker = automation.ControlViewWalker().map_err(|e| e.to_string())?;
        let mut nodes = VecDeque::from([window]);
        let mut controls = Vec::new();
        let mut applications = HashMap::new();
        let started = Instant::now();
        let mut processed = 0;
        while let Some(node) = nodes.pop_front() {
            if processed >= 220 || started.elapsed() > Duration::from_millis(850) {
                break;
            }
            processed += 1;
            if let Some(control) = describe(&node, &mut applications) {
                controls.push((control, node.clone()));
            }
            if let Ok(mut child) = walker.GetFirstChildElement(&node) {
                loop {
                    if nodes.len() >= 160 || started.elapsed() > Duration::from_millis(850) {
                        break;
                    }
                    let sibling = walker.GetNextSiblingElement(&child);
                    nodes.push_back(child);
                    match sibling {
                        Ok(next) => child = next,
                        Err(_) => break,
                    }
                }
            }
        }
        target.validate()?;
        callback(controls)
    }
}

fn runtime_id(node: &IUIAutomationElement) -> Option<Vec<i32>> {
    unsafe {
        let array = node.GetRuntimeId().ok()?;
        if array.is_null() {
            return None;
        }
        let runtime = (|| {
            if SafeArrayGetDim(array) != 1 {
                return None;
            }
            let last = SafeArrayGetUBound(array, 1).ok()?;
            let first = SafeArrayGetLBound(array, 1).ok()?;
            let size = i64::from(last) - i64::from(first) + 1;
            if !(1..=64).contains(&size) {
                return None;
            }
            let mut data = std::ptr::null_mut();
            SafeArrayAccessData(array, &mut data).ok()?;
            let values = (!data.is_null())
                .then(|| std::slice::from_raw_parts(data.cast::<i32>(), size as usize).to_vec());
            let _ = SafeArrayUnaccessData(array);
            values
        })();
        let _ = SafeArrayDestroy(array);
        runtime
    }
}

fn calculator_button(id: &str) -> bool {
    matches!(
        id,
        "equalButton"
            | "plusButton"
            | "minusButton"
            | "multiplyButton"
            | "divideButton"
            | "decimalSeparatorButton"
            | "clearButton"
    ) || id
        .strip_prefix("num")
        .and_then(|value| value.strip_suffix("Button"))
        .is_some_and(|value| value.len() == 1 && value.as_bytes()[0].is_ascii_digit())
}

unsafe fn describe(
    node: &IUIAutomationElement,
    applications: &mut HashMap<u32, AppKind>,
) -> Option<Control> {
    unsafe {
        if node.CurrentIsPassword().ok()?.as_bool()
            || !node.CurrentIsEnabled().ok()?.as_bool()
            || node.CurrentIsOffscreen().ok()?.as_bool()
        {
            return None;
        }
        let role = node.CurrentControlType().ok()?.0;
        let bounds = node.CurrentBoundingRectangle().ok()?;
        if bounds.right <= bounds.left || bounds.bottom <= bounds.top {
            return None;
        }
        let name: String = node
            .CurrentName()
            .ok()?
            .to_string()
            .chars()
            .take(120)
            .collect();
        let process = u32::try_from(node.CurrentProcessId().ok()?).ok()?;
        let app = *applications
            .entry(process)
            .or_insert_with(|| app_kind(process));
        let class = node.CurrentClassName().ok()?.to_string();
        let automation_id = node.CurrentAutomationId().ok()?.to_string();
        let mut actions = Vec::new();
        if app == AppKind::Calculator
            && role == UIA_ButtonControlTypeId.0
            && calculator_button(&automation_id)
            && node
                .GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
                .is_ok()
        {
            actions.push("invoke");
        }
        if node
            .GetCurrentPatternAs::<IUIAutomationScrollPattern>(UIA_ScrollPatternId)
            .is_ok()
        {
            actions.push("scroll");
        }
        if app == AppKind::Notepad
            && (class == "RichEditD2DPT" || (class == "Edit" && automation_id == "15"))
            && node
                .GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                .and_then(|pattern| pattern.CurrentIsReadOnly())
                .is_ok_and(|read_only| !read_only.as_bool())
        {
            actions.push("set_text");
        }
        let runtime_id = if actions.is_empty() {
            Vec::new()
        } else {
            runtime_id(node).unwrap_or_else(|| {
                actions.clear();
                Vec::new()
            })
        };
        if actions.is_empty() && name.trim().is_empty() {
            return None;
        }
        Some(Control {
            name,
            bounds: [bounds.left, bounds.top, bounds.right, bounds.bottom],
            actions,
            automation_id,
            class,
            role,
            process,
            runtime_id,
        })
    }
}

pub fn inspect(target: &Target) -> Result<Vec<Control>, String> {
    with_controls(target, |controls| {
        Ok(controls.into_iter().map(|(control, _)| control).collect())
    })
}

pub fn perform(
    target: &Target,
    control: &Control,
    action: &str,
    text: &str,
    down: bool,
    claim: impl FnOnce() -> Result<(), String>,
) -> Result<String, String> {
    with_controls(target, |controls| {
        let display = (action == "invoke")
            .then(|| {
                controls.iter().find_map(|(item, node)| {
                    (item.process == control.process && item.automation_id == "CalculatorResults")
                        .then(|| node.clone())
                })
            })
            .flatten();
        let mut matches = controls.into_iter().filter(|(fresh, _)| fresh == control);
        let (_, node) = matches.next().ok_or("控件已变化，请重新观察")?;
        if matches.next().is_some() || !control.actions.contains(&action) || !target.foreground() {
            return Err("控件无法唯一确认或目标已失焦".into());
        }
        unsafe {
            match action {
                "invoke" => {
                    let pattern = node
                        .GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
                        .map_err(|e| e.to_string())?;
                    let before = display.as_ref().and_then(|value| value.CurrentName().ok());
                    claim()?;
                    pattern.Invoke().map_err(|e| e.to_string())?;
                    if let (Some(display), Some(before)) = (display, before) {
                        if let Ok(after) = display.CurrentName() {
                            if before != after {
                                return Ok(format!("已确认计算器显示变化 · {}", after.to_string()));
                            }
                        }
                    }
                    Ok("按钮操作已发出，请核对目标窗口".into())
                }
                "scroll" => {
                    let pattern = node
                        .GetCurrentPatternAs::<IUIAutomationScrollPattern>(UIA_ScrollPatternId)
                        .map_err(|e| e.to_string())?;
                    let before = pattern
                        .CurrentVerticalScrollPercent()
                        .map_err(|e| e.to_string())?;
                    if !pattern
                        .CurrentVerticallyScrollable()
                        .is_ok_and(|value| value.as_bool())
                    {
                        return Err("此区域无法垂直滚动".into());
                    }
                    claim()?;
                    let amount = if down {
                        ScrollAmount_LargeIncrement
                    } else {
                        ScrollAmount_LargeDecrement
                    };
                    pattern
                        .Scroll(ScrollAmount_NoAmount, amount)
                        .map_err(|e| e.to_string())?;
                    match pattern.CurrentVerticalScrollPercent() {
                        Ok(after) if (before - after).abs() > 0.01 => {
                            Ok("已确认滚动位置变化".into())
                        }
                        _ => Ok("滚动指令已发出，尚未确认位置变化".into()),
                    }
                }
                "set_text" => {
                    let pattern = node
                        .GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                        .map_err(|e| e.to_string())?;
                    if !node
                        .CurrentHasKeyboardFocus()
                        .is_ok_and(|value| value.as_bool())
                        || pattern
                            .CurrentIsReadOnly()
                            .is_ok_and(|value| value.as_bool())
                        || !pattern.CurrentValue().is_ok_and(|value| value.is_empty())
                    {
                        return Err("只支持写入已聚焦且为空的可验证编辑区".into());
                    }
                    claim()?;
                    pattern
                        .SetValue(&windows::core::BSTR::from(text))
                        .map_err(|e| e.to_string())?;
                    match pattern.CurrentValue() {
                        Ok(value) if value.to_string() == text => Ok("已回读确认写入".into()),
                        _ => Ok("输入已发出，尚未确认文本".into()),
                    }
                }
                _ => Err("不支持的桌面动作".into()),
            }
        }
    })
}

#[derive(Default)]
struct FrameState {
    active: bool,
    frame: Option<Arc<WindowFrame>>,
    error: Option<String>,
}

struct WindowFrame {
    bounds: [i32; 4],
    pixels: image::RgbaImage,
    jpeg: OnceLock<Result<String, String>>,
}

impl WindowFrame {
    fn jpeg(&self) -> Result<String, String> {
        self.jpeg
            .get_or_init(|| {
                let (width, height) = self.pixels.dimensions();
                let (out_width, out_height) = if width > 1280 || height > 900 {
                    let scale = (1280.0 / f64::from(width)).min(900.0 / f64::from(height));
                    (
                        (f64::from(width) * scale) as u32,
                        (f64::from(height) * scale) as u32,
                    )
                } else {
                    (width, height)
                };
                let pixels = if (width, height) == (out_width, out_height) {
                    std::borrow::Cow::Borrowed(&self.pixels)
                } else {
                    std::borrow::Cow::Owned(image::imageops::thumbnail(
                        &self.pixels,
                        out_width.max(1),
                        out_height.max(1),
                    ))
                };
                let rgb = image::RgbImage::from_fn(pixels.width(), pixels.height(), |x, y| {
                    let [red, green, blue, _] = pixels.get_pixel(x, y).0;
                    image::Rgb([red, green, blue])
                });
                let mut jpeg = Vec::new();
                image::codecs::jpeg::JpegEncoder::new_with_quality(&mut jpeg, 83)
                    .encode_image(&rgb)
                    .map_err(|error| error.to_string())?;
                Ok(STANDARD.encode(jpeg))
            })
            .clone()
    }
}

#[derive(Default)]
pub struct WindowFrames {
    state: Mutex<FrameState>,
    updated: Condvar,
}

struct FrameHandler {
    frames: Arc<WindowFrames>,
    target: Target,
    stop: Arc<CancellationToken>,
    scratch: Vec<u8>,
}

impl GraphicsCaptureApiHandler for FrameHandler {
    type Flags = (Arc<WindowFrames>, Target, Arc<CancellationToken>);
    type Error = Box<dyn std::error::Error + Send + Sync>;

    fn new(ctx: Context<Self::Flags>) -> Result<Self, Self::Error> {
        let (frames, target, stop) = ctx.flags;
        Ok(Self {
            frames,
            target,
            stop,
            scratch: Vec::new(),
        })
    }

    fn on_frame_arrived(
        &mut self,
        frame: &mut Frame,
        control: InternalCaptureControl,
    ) -> Result<(), Self::Error> {
        if self.stop.is_cancelled() {
            control.stop();
            return Ok(());
        }
        let Ok(rect) = self.target.rect() else {
            self.stop.cancel();
            control.stop();
            return Ok(());
        };
        let (width, height) = (frame.width(), frame.height());
        let result = (|| -> Result<WindowFrame, Self::Error> {
            let buffer = frame.buffer()?;
            let data = buffer.as_nopadding_buffer(&mut self.scratch);
            let Some(pixels) = image::RgbaImage::from_raw(width, height, data.to_vec()) else {
                return Err("窗口图像尺寸无效".into());
            };
            Ok(WindowFrame {
                bounds: rect,
                pixels,
                jpeg: OnceLock::new(),
            })
        })();
        if !self.stop.is_cancelled() {
            let mut state = self.frames.state.lock().unwrap();
            match result {
                Ok(frame) => {
                    state.frame = Some(Arc::new(frame));
                    state.error = None;
                }
                Err(error) => state.error = Some(error.to_string()),
            }
            self.frames.updated.notify_all();
        }
        Ok(())
    }

    fn on_closed(&mut self) -> Result<(), Self::Error> {
        self.stop.cancel();
        self.frames.updated.notify_all();
        Ok(())
    }
}

impl WindowFrames {
    pub fn observed(&self) -> bool {
        let state = self.state.lock().unwrap();
        state.active && state.frame.is_some() && state.error.is_none()
    }

    pub fn snapshot(
        self: &Arc<Self>,
        target: &Target,
        cancel: Arc<CancellationToken>,
    ) -> Result<String, String> {
        let rect = target.rect()?;
        let mut state = self.state.lock().unwrap();
        if !state.active && state.error.is_none() && !cancel.is_cancelled() {
            state.active = true;
            let frames = self.clone();
            let owner = target.clone();
            let stop = cancel.clone();
            let launched = thread::Builder::new()
                .name("milevia-window-capture".into())
                .spawn(move || {
                    let result = frames.capture(owner, stop);
                    let mut state = frames.state.lock().unwrap();
                    state.frame = None;
                    state.active = false;
                    state.error = result.err();
                    frames.updated.notify_all();
                });
            if launched.is_err() {
                state.active = false;
                return Err("无法启动窗口采集线程".into());
            }
        }
        let started = Instant::now();
        loop {
            if cancel.is_cancelled() {
                return Err("窗口捕获已停止".into());
            }
            if let Some(error) = &state.error {
                return Err(error.clone());
            }
            if let Some(frame) = state.frame.clone().filter(|frame| frame.bounds == rect) {
                drop(state);
                let jpeg = frame.jpeg()?;
                if cancel.is_cancelled() || target.rect()? != rect {
                    return Err("窗口在截图期间已变化，请重新观察".into());
                }
                return Ok(jpeg);
            }
            if started.elapsed() >= Duration::from_secs(2) {
                return Err("没有收到可用的窗口图像，请恢复目标窗口后重试".into());
            }
            state = self
                .updated
                .wait_timeout(state, Duration::from_millis(50))
                .unwrap()
                .0;
        }
    }

    fn capture(
        self: &Arc<Self>,
        target: Target,
        stop: Arc<CancellationToken>,
    ) -> Result<(), String> {
        target.validate()?;
        let target_closed = target.binding.closed.clone();
        let cursor = if GraphicsCaptureApi::is_cursor_settings_supported().unwrap_or(false) {
            CursorCaptureSettings::WithoutCursor
        } else {
            CursorCaptureSettings::Default
        };
        let secondary = if GraphicsCaptureApi::is_secondary_windows_supported().unwrap_or(false) {
            SecondaryWindowSettings::Exclude
        } else {
            SecondaryWindowSettings::Default
        };
        let settings = Settings::new(
            BoundCapture(
                target.binding.item.clone(),
                Window::from_raw_hwnd(target.hwnd().0),
            ),
            cursor,
            DrawBorderSettings::Default,
            secondary,
            MinimumUpdateIntervalSettings::Default,
            DirtyRegionSettings::Default,
            ColorFormat::Rgba8,
            (self.clone(), target, stop.clone()),
        );
        let capture = FrameHandler::start_free_threaded(settings)
            .map_err(|error| format!("无法捕获窗口：{error}"))?;
        // The window lifetime hook can report destruction without a capture Closed event.
        while !stop.is_cancelled() && !target_closed.is_cancelled() && !capture.is_finished() {
            thread::sleep(Duration::from_millis(25));
        }
        stop.cancel();
        let _ = capture.stop();
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::process::{Child, Command, Stdio};
    use windows::Win32::{
        Foundation::{LPARAM, WPARAM},
        UI::WindowsAndMessaging::{PostMessageW, WM_CLOSE},
    };

    struct Fixture(Child);

    impl Drop for Fixture {
        fn drop(&mut self) {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }

    #[test]
    #[ignore = "requires an unlocked, interactive Windows desktop"]
    fn captures_only_the_chosen_window_and_refuses_after_stop() -> Result<(), String> {
        let title = format!("Milevia capture test {}", uuid::Uuid::new_v4());
        let script = r#"
Add-Type -AssemblyName System.Windows.Forms
$form = New-Object Windows.Forms.Form
$form.Text = $env:MILEVIA_ASSISTANT_FIXTURE_TITLE
$form.Width = 480
$form.Height = 320
$form.BackColor = [System.Drawing.Color]::FromArgb(42, 108, 151)
$button = New-Object Windows.Forms.Button
$button.Text = 'Capture test button'
$button.Width = 180
$form.Controls.Add($button)
[void]$form.ShowDialog()
"#;
        let mut fixture = Fixture(
            Command::new("powershell.exe")
                .args([
                    "-NoProfile",
                    "-NonInteractive",
                    "-WindowStyle",
                    "Hidden",
                    "-Command",
                    script,
                ])
                .env("MILEVIA_ASSISTANT_FIXTURE_TITLE", &title)
                .stdout(Stdio::null())
                .stderr(Stdio::null())
                .spawn()
                .map_err(|error| error.to_string())?,
        );
        let started = Instant::now();
        let target = loop {
            if let Some(window) = windows()?.into_iter().find(|window| window.title == title) {
                break window;
            }
            if fixture
                .0
                .try_wait()
                .map_err(|error| error.to_string())?
                .is_some()
                || started.elapsed() > Duration::from_secs(10)
            {
                return Err("The capture fixture window did not open".into());
            }
            thread::sleep(Duration::from_millis(75));
        };
        let frames = Arc::new(WindowFrames::default());
        assert!(!frames.observed());
        let stop = Arc::new(CancellationToken::new());
        let jpeg = frames.snapshot(&target, stop.clone())?;
        assert!(frames.observed());
        let bytes = STANDARD.decode(jpeg).map_err(|error| error.to_string())?;
        let image = image::load_from_memory_with_format(&bytes, image::ImageFormat::Jpeg)
            .map_err(|error| error.to_string())?;
        assert!((360..=1100).contains(&image.width()));
        assert!((240..=800).contains(&image.height()));
        let image = image.to_rgb8();
        let background = image.get_pixel(image.width() / 2, image.height() / 2).0;
        assert!(background
            .into_iter()
            .zip([42, 108, 151])
            .all(|(actual, expected)| actual.abs_diff(expected) <= 10));
        let controls = inspect(&target)?;
        assert!(controls
            .iter()
            .any(|control| control.name == "Capture test button"));
        stop.cancel();
        assert!(frames.snapshot(&target, stop).is_err());
        let stopped = Instant::now();
        while frames.state.lock().unwrap().active && stopped.elapsed() < Duration::from_secs(3) {
            thread::sleep(Duration::from_millis(25));
        }
        assert!(
            !frames.state.lock().unwrap().active,
            "capture session did not close"
        );
        assert!(!frames.observed());
        let listed_only = windows()?
            .into_iter()
            .find(|window| window.title == title)
            .ok_or("The capture fixture is no longer listed")?;
        let next_stop = Arc::new(CancellationToken::new());
        let next_frames = Arc::new(WindowFrames::default());
        next_frames.snapshot(&target, next_stop.clone())?;
        unsafe { PostMessageW(Some(target.hwnd()), WM_CLOSE, WPARAM(0), LPARAM(0)) }
            .map_err(|error| error.to_string())?;
        let destroyed = Instant::now();
        while (!target.binding.closed.is_cancelled()
            || !listed_only.binding.closed.is_cancelled()
            || next_frames.observed())
            && destroyed.elapsed() < Duration::from_secs(3)
        {
            thread::sleep(Duration::from_millis(25));
        }
        assert!(
            target.binding.closed.is_cancelled(),
            "the original window binding did not close"
        );
        assert!(target.validate().is_err());
        assert!(listed_only.binding.closed.is_cancelled());
        assert!(listed_only.validate().is_err());
        assert!(next_stop.is_cancelled());
        assert!(!next_frames.observed());
        Ok(())
    }
}
