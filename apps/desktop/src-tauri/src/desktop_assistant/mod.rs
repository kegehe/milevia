mod providers;
mod windows_native;

use std::{
    collections::VecDeque,
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tauri::{
    AppHandle, Emitter, Manager, WebviewUrl, WebviewWindow, WebviewWindowBuilder, WindowEvent,
};
use tauri_plugin_global_shortcut::{GlobalShortcutExt, ShortcutState};
use tokio_util::sync::CancellationToken;
use windows_native::{Control, Target};

const LABEL: &str = "desktop-assistant";
const TALK: &str = "Ctrl+Alt+Space";
const STOP: &str = "Ctrl+Alt+Escape";
const APPLY: &str = "Ctrl+Alt+Enter";
const ACTION_LIFETIME: Duration = Duration::from_secs(45);
// 首页、托盘和全局快捷键都可能从后台线程同时打开助手。
static WINDOW_OPEN_LOCK: Mutex<()> = Mutex::new(());

#[derive(Clone)]
struct Session {
    target: Target,
    stop: Arc<CancellationToken>,
    id: String,
    controls: Arc<[Control]>,
    rect: [i32; 4],
    observed: Option<(Instant, String)>,
    frames: Arc<windows_native::WindowFrames>,
    quick_scroll: bool,
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct Action {
    kind: String,
    index: usize,
    #[serde(default)]
    text: String,
    #[serde(default = "yes")]
    down: bool,
}

fn yes() -> bool {
    true
}

#[derive(Clone)]
struct Proposal {
    id: String,
    session: String,
    action: Action,
    control: Control,
    created: Instant,
    presented: bool,
}

#[derive(Default)]
struct State {
    windows: Vec<Target>,
    active: Option<Session>,
    proposal: Option<Proposal>,
    executing: bool,
    stop_registered: bool,
    talk_registered: bool,
    apply_registered: bool,
    talk_active: bool,
    live: Option<Arc<CancellationToken>>,
    gemini: Option<(String, tokio::sync::mpsc::Sender<String>)>,
    speech: Option<Arc<CancellationToken>>,
    intent: u64,
    timings: VecDeque<Timing>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Timing {
    operation: &'static str,
    duration_ms: u64,
    succeeded: bool,
}

impl State {
    fn revoke(&mut self) {
        if let Some(session) = self.active.take() {
            session.stop.cancel();
        }
        if let Some(live) = self.live.take() {
            live.cancel();
        }
        if let Some(speech) = self.speech.take() {
            speech.cancel();
        }
        self.gemini = None;
        self.proposal = None;
        self.intent = self.intent.wrapping_add(1);
        self.talk_active = false;
    }
}

#[derive(Clone, Default)]
pub struct Assistant(Arc<Mutex<State>>);

impl Assistant {
    fn record(&self, operation: &'static str, started: Instant, succeeded: bool) {
        let mut state = self.0.lock().unwrap();
        if state.timings.len() == 20 {
            state.timings.pop_front();
        }
        state.timings.push_back(Timing {
            operation,
            duration_ms: started.elapsed().as_millis() as u64,
            succeeded,
        });
    }

    fn stop(&self) {
        self.0.lock().unwrap().revoke();
    }

    fn session(&self) -> Result<Session, String> {
        self.0
            .lock()
            .unwrap()
            .active
            .clone()
            .ok_or("请先授权一个窗口".into())
    }

    fn check(&self, session: &Session) -> Result<(), String> {
        if session.stop.is_cancelled()
            || self
                .0
                .lock()
                .unwrap()
                .active
                .as_ref()
                .is_none_or(|active| active.id != session.id)
        {
            return Err("当前桌面会话已结束".into());
        }
        session.target.validate()
    }

    fn clear_proposal(&self) -> u64 {
        let mut state = self.0.lock().unwrap();
        if let Some(speech) = state.speech.take() {
            speech.cancel();
        }
        state.proposal = None;
        state.intent = state.intent.wrapping_add(1);
        state.intent
    }
}

pub fn stop(app: &AppHandle) {
    app.state::<Assistant>().stop();
    let _ = app.emit_to(LABEL, "desktop-assistant-stopped", ());
}

pub fn register(app: &AppHandle) {
    let global = app.global_shortcut();
    let stop_registered = global.register(STOP).is_ok();
    let talk_registered = global.register(TALK).is_ok();
    let apply_registered = global.register(APPLY).is_ok();
    let assistant = app.state::<Assistant>();
    let mut state = assistant.0.lock().unwrap();
    state.stop_registered = stop_registered;
    state.talk_registered = talk_registered;
    state.apply_registered = apply_registered;
    drop(state);
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        let mut monitor = tokio::time::interval(Duration::from_millis(150));
        loop {
            monitor.tick().await;
            let assistant = app.state::<Assistant>();
            if let Ok(session) = assistant.session() {
                if session.stop.is_cancelled() || session.target.validate().is_err() {
                    let mut state = assistant.0.lock().unwrap();
                    if state
                        .active
                        .as_ref()
                        .is_some_and(|active| active.id == session.id)
                    {
                        state.revoke();
                        let _ = app.emit_to(LABEL, "desktop-assistant-stopped", ());
                    }
                }
            }
        }
    });
}

pub fn shortcut(
    app: &AppHandle,
    shortcut: &tauri_plugin_global_shortcut::Shortcut,
    state: ShortcutState,
) {
    let matches = |combo: &str| {
        combo
            .parse::<tauri_plugin_global_shortcut::Shortcut>()
            .is_ok_and(|registered| registered == *shortcut)
    };
    if matches(STOP) && state == ShortcutState::Pressed {
        stop(app);
    } else if matches(TALK) {
        app.state::<Assistant>().0.lock().unwrap().talk_active = state == ShortcutState::Pressed;
        if state == ShortcutState::Pressed {
            let app = app.clone();
            tauri::async_runtime::spawn_blocking(move || {
                if open_window(&app, false).is_ok()
                    && app.state::<Assistant>().0.lock().unwrap().talk_active
                {
                    let _ = app.emit_to(LABEL, "desktop-assistant-talk", true);
                }
            });
        } else {
            let _ = app.emit_to(LABEL, "desktop-assistant-talk", false);
        }
    } else if matches(APPLY) && state == ShortcutState::Pressed {
        let assistant = app.state::<Assistant>().inner().clone();
        let id = assistant
            .0
            .lock()
            .unwrap()
            .proposal
            .as_ref()
            .filter(|proposal| proposal.presented)
            .map(|proposal| proposal.id.clone());
        let Some(id) = id else { return };
        let app = app.clone();
        tauri::async_runtime::spawn(async move {
            let started = Instant::now();
            let result = execute(assistant.clone(), id.clone(), false).await;
            assistant.record("execute", started, result.is_ok());
            let _ = app.emit_to(
                LABEL,
                "desktop-assistant-action",
                json!({"id":id,"result":result}),
            );
        });
    }
}

fn open_window(app: &AppHandle, focus: bool) -> Result<(), String> {
    let _opening = WINDOW_OPEN_LOCK
        .lock()
        .map_err(|_| "桌面助手窗口状态不可用")?;
    if let Some(window) = app.get_webview_window(LABEL) {
        window.show().map_err(|e| e.to_string())?;
        if focus {
            window.unminimize().map_err(|e| e.to_string())?;
            window.set_focus().map_err(|e| e.to_string())?;
        }
        return Ok(());
    }
    let (base, token) = crate::sidecar_snapshot(app).ok_or("本机控制服务未就绪")?;
    let window = WebviewWindowBuilder::new(app, LABEL, WebviewUrl::App("index.html".into()))
        .title("Milevia 桌面助手")
        .inner_size(420.0, 310.0)
        .min_inner_size(330.0, 275.0)
        .always_on_top(true)
        .focused(focus)
        .use_https_scheme(true)
        .initialization_script(crate::runtime_init_script(&base, &token, LABEL))
        .on_navigation(crate::navigation_allowed)
        .on_new_window(|_, _| tauri::webview::NewWindowResponse::Deny)
        .build()
        .map_err(|e| e.to_string())?;
    let app = app.clone();
    window.on_window_event(move |event| {
        if matches!(
            event,
            WindowEvent::CloseRequested { .. } | WindowEvent::Destroyed
        ) {
            stop(&app);
        }
    });
    Ok(())
}

#[cfg(all(test, windows))]
#[test]
#[ignore = "requires an interactive Windows session with WebView2"]
fn reopening_the_assistant_restores_its_minimized_window() {
    let profile = tempfile::tempdir().unwrap();
    let app = tauri::Builder::default()
        .any_thread()
        .build(tauri::generate_context!())
        .unwrap();
    let window = WebviewWindowBuilder::new(
        &app,
        LABEL,
        WebviewUrl::External(url::Url::parse("about:blank").unwrap()),
    )
    .data_directory(profile.path().to_owned())
    .build()
    .unwrap();

    window.minimize().unwrap();
    assert!(window.is_minimized().unwrap());
    open_window(app.handle(), true).unwrap();

    let restored = app.get_webview_window(LABEL).unwrap();
    assert_eq!(restored.hwnd().unwrap(), window.hwnd().unwrap());
    assert!(!restored.is_minimized().unwrap());
}

#[tauri::command]
pub async fn open_desktop_assistant(window: WebviewWindow) -> Result<(), String> {
    if !matches!(window.label(), "main" | "tray-panel") {
        return Err("此窗口无法打开桌面助手".into());
    }
    let app = window.app_handle().clone();
    worker(move || open_window(&app, true)).await
}

#[derive(Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
enum Request {
    Status,
    Timings,
    Windows,
    Select {
        id: String,
    },
    Inspect,
    Snapshot,
    Local {
        text: String,
    },
    QuickScroll {
        enabled: bool,
    },
    Propose {
        action: Action,
        observation: String,
    },
    Execute {
        id: String,
    },
    PresentProposal {
        id: String,
    },
    Stop,
    Transcribe {
        audio: String,
        port: u16,
    },
    Analyze {
        text: String,
        key: String,
        model: String,
        port: Option<u16>,
    },
    OpenaiLive {
        key: String,
        sdp: String,
    },
    GeminiStart {
        key: String,
        model: String,
        id: String,
    },
    GeminiAudio {
        audio: String,
        id: String,
    },
    CancelProposal,
}

#[tauri::command]
pub async fn desktop_assistant(window: WebviewWindow, request: Value) -> Result<Value, String> {
    if window.label() != LABEL {
        return Err("桌面助手接口仅供其专用窗口使用".into());
    }
    let request: Request = serde_json::from_value(request).map_err(|_| "桌面助手请求无效")?;
    let assistant = window.state::<Assistant>().inner().clone();
    let app = window.app_handle().clone();
    let operation = match &request {
        Request::Inspect => Some("inspect"),
        Request::Snapshot => Some("snapshot"),
        Request::Local { .. } => Some("local"),
        Request::Execute { .. } => Some("execute"),
        Request::Transcribe { .. } => Some("transcribe"),
        Request::Analyze { .. } => Some("analyze"),
        Request::OpenaiLive { .. } | Request::GeminiStart { .. } => Some("connect"),
        _ => None,
    };
    let started = Instant::now();
    let result = handle_request(&app, &assistant, request).await;
    if let Some(operation) = operation {
        assistant.record(operation, started, result.is_ok());
    }
    result
}

async fn handle_request(
    app: &AppHandle,
    assistant: &Assistant,
    request: Request,
) -> Result<Value, String> {
    match request {
        Request::Status => {
            let state = assistant.0.lock().unwrap();
            Ok(json!({
                "target": state.active.as_ref().map(|session| &session.target),
                "stopAvailable": state.stop_registered, "talkAvailable": state.talk_registered,
                "applyAvailable": state.apply_registered, "talkActive": state.talk_active,
            }))
        }
        Request::Timings => Ok(json!(assistant.0.lock().unwrap().timings)),
        Request::Windows => {
            let windows = worker(windows_native::windows).await?;
            let choices = windows
                .iter()
                .map(|window| {
                    json!({"id": window.id, "title": window.title, "foreground": window.foreground()})
                })
                .collect::<Vec<_>>();
            assistant.0.lock().unwrap().windows = windows;
            Ok(json!(choices))
        }
        Request::Select { id } => {
            let (target, intent) = {
                let mut state = assistant.0.lock().unwrap();
                let target = state.windows.iter().find(|target| target.id == id).cloned();
                state.revoke();
                (target.ok_or("窗口列表已失效，请刷新")?, state.intent)
            };
            let rect = target.rect()?;
            let mut state = assistant.0.lock().unwrap();
            if state.intent != intent {
                return Err("选窗期间指令已取消或更新，请重新选择".into());
            }
            state.active = Some(Session {
                target: target.clone(),
                stop: Arc::new(CancellationToken::new()),
                id: uuid::Uuid::new_v4().to_string(),
                controls: Arc::from([]),
                rect,
                observed: None,
                frames: Arc::new(windows_native::WindowFrames::default()),
                quick_scroll: false,
            });
            Ok(json!(target))
        }
        Request::Inspect => {
            let intent = assistant.clear_proposal();
            Ok(json!(inspect(assistant, intent).await?))
        }
        Request::Snapshot => Ok(json!(snapshot(assistant, None).await?)),
        Request::Local { text } => {
            let result = local(assistant, &text).await?;
            let quick = {
                let state = assistant.0.lock().unwrap();
                state
                    .active
                    .as_ref()
                    .is_some_and(|session| session.quick_scroll && session.target.foreground())
                    && state.proposal.as_ref().is_some_and(|proposal| {
                        proposal.action.kind == "scroll"
                            && Some(proposal.id.as_str()) == result["id"].as_str()
                    })
            };
            if quick {
                let id = result["id"]
                    .as_str()
                    .map(str::to_owned)
                    .ok_or("缺少待执行动作")?;
                Ok(json!({"description":execute(assistant.clone(), id, false).await?}))
            } else {
                Ok(result)
            }
        }
        Request::QuickScroll { enabled } => {
            let mut state = assistant.0.lock().unwrap();
            if enabled && !state.stop_registered {
                return Err("停止快捷键不可用".into());
            }
            state
                .active
                .as_mut()
                .ok_or("请先授权一个窗口")?
                .quick_scroll = enabled;
            Ok(Value::Null)
        }
        Request::Propose {
            action,
            observation,
        } => {
            let intent = assistant.clear_proposal();
            propose(assistant, action, intent, Some(&observation))
        }
        Request::Execute { id } => Ok(json!(execute(assistant.clone(), id, true).await?)),
        Request::PresentProposal { id } => {
            let mut state = assistant.0.lock().unwrap();
            if let Some(proposal) = state.proposal.as_mut().filter(|proposal| proposal.id == id) {
                proposal.presented = true;
            }
            Ok(Value::Null)
        }
        Request::Stop => {
            stop(app);
            Ok(Value::Null)
        }
        Request::CancelProposal => {
            assistant.clear_proposal();
            Ok(Value::Null)
        }
        Request::Transcribe { audio, port } => {
            let stop = Arc::new(CancellationToken::new());
            {
                let mut state = assistant.0.lock().unwrap();
                if let Some(previous) = state.speech.replace(stop.clone()) {
                    previous.cancel();
                }
            }
            tokio::select! {
                biased;
                _ = stop.cancelled() => Err("转写已取消".into()),
                result = providers::transcribe(audio, port) => result.map(|text| json!(text)),
            }
        }
        Request::Analyze {
            text,
            key,
            model,
            port,
        } => providers::analyze(assistant, text, key, model, port).await,
        Request::OpenaiLive { key, sdp } => providers::openai_live(assistant, key, sdp).await,
        Request::GeminiStart { key, model, id } => {
            providers::gemini(app.clone(), assistant.clone(), key, model, id).await?;
            Ok(Value::Null)
        }
        Request::GeminiAudio { audio, id } => {
            if audio.len() > 32000 {
                return Err("音频帧过大".into());
            }
            let tx = assistant
                .0
                .lock()
                .unwrap()
                .gemini
                .as_ref()
                .filter(|(live_id, _)| *live_id == id)
                .map(|(_, tx)| tx.clone())
                .ok_or("实时会话未就绪")?;
            tx.try_send(audio)
                .map_err(|_| "实时音频通道繁忙".to_string())?;
            Ok(Value::Null)
        }
    }
}

async fn worker<T: Send + 'static>(
    work: impl FnOnce() -> Result<T, String> + Send + 'static,
) -> Result<T, String> {
    tauri::async_runtime::spawn_blocking(work)
        .await
        .map_err(|_| "桌面后台操作已中断")?
}

#[derive(Serialize)]
struct Inspection {
    id: String,
    controls: Vec<Control>,
}

async fn inspect(assistant: &Assistant, intent: u64) -> Result<Inspection, String> {
    let session = assistant.session()?;
    // A listed HWND does not grant access to UI Automation. First verify that
    // its original capture item still produces a frame for this session.
    if !session.frames.observed() {
        snapshot(assistant, Some(&session)).await?;
    }
    let target = session.target.clone();
    let before = target.rect()?;
    let controls = worker(move || windows_native::inspect(&target)).await?;
    assistant.check(&session)?;
    if session.target.rect()? != before {
        return Err("窗口位置或尺寸已变化，请重新观察".into());
    }
    let mut state = assistant.0.lock().unwrap();
    if state.intent != intent {
        return Err("控件观察已经取消".into());
    }
    let current = state
        .active
        .as_mut()
        .filter(|current| current.id == session.id)
        .ok_or("窗口授权已经变化")?;
    current.controls = Arc::from(controls.clone());
    current.rect = before;
    let id = uuid::Uuid::new_v4().to_string();
    current.observed = Some((Instant::now(), id.clone()));
    Ok(Inspection { id, controls })
}

async fn snapshot(assistant: &Assistant, expected: Option<&Session>) -> Result<String, String> {
    let session = assistant.session()?;
    if expected.is_some_and(|expected| expected.id != session.id) {
        return Err("窗口授权已经变化".into());
    }
    let capture = session.clone();
    let image = worker(move || capture.frames.snapshot(&capture.target, capture.stop)).await?;
    assistant.check(&session)?;
    Ok(image)
}

fn propose(
    assistant: &Assistant,
    action: Action,
    intent: u64,
    observation: Option<&str>,
) -> Result<Value, String> {
    let observed_session = assistant.session()?;
    let current_rect = observed_session.target.rect()?;
    let mut state = assistant.0.lock().unwrap();
    if state.intent != intent {
        return Err("指令已取消或被更新".into());
    }
    let session = state
        .active
        .as_ref()
        .filter(|session| session.id == observed_session.id)
        .ok_or("窗口授权已经变化")?;
    if session.stop.is_cancelled()
        || !session.frames.observed()
        || session.observed.as_ref().is_none_or(|(observed, id)| {
            observed.elapsed() > ACTION_LIFETIME
                || observation.is_some_and(|expected| expected != id.as_str())
        })
        || current_rect != session.rect
    {
        return Err("控件观察已过期，请重新观察".into());
    }
    let control = session
        .controls
        .get(action.index)
        .cloned()
        .ok_or("找不到目标控件")?;
    if action.kind == "point" {
        return Ok(
            json!({"description":control.name,"bounds":control.bounds,"windowBounds":session.rect}),
        );
    }
    if !state.stop_registered || !control.actions.contains(&action.kind.as_str()) {
        return Err("此动作不可执行，可改为指引".into());
    }
    if action.kind == "set_text"
        && (action.text.trim().is_empty()
            || action.text.chars().count() > 1500
            || action
                .text
                .chars()
                .any(|value| value.is_control() && value != '\n'))
    {
        return Err("请输入 1 至 1500 字的普通文本".into());
    }
    if action.kind == "invoke" && risky_button(&control.name) {
        return Err("此按钮涉及敏感操作，请手动处理".into());
    }
    let id = uuid::Uuid::new_v4().to_string();
    let description = format!(
        "{} · {}",
        match action.kind.as_str() {
            "invoke" => "点击",
            "scroll" if action.down => "向下滚动",
            "scroll" => "向上滚动",
            _ => "写入空白编辑框",
        },
        control.name
    );
    let scroll = action.kind == "scroll";
    let text = action.text.clone();
    state.proposal = Some(Proposal {
        id: id.clone(),
        session: session.id.clone(),
        action,
        control,
        created: Instant::now(),
        presented: false,
    });
    Ok(json!({"id":id,"description":description,"text":text,"scroll":scroll}))
}

fn risky_button(name: &str) -> bool {
    let label = name.trim().to_lowercase();
    label.is_empty()
        || [
            "删除",
            "发送",
            "提交",
            "付款",
            "购买",
            "支付",
            "确认",
            "登录",
            "授权",
            "卸载",
            "重置",
            "关闭",
            "delete",
            "send",
            "submit",
            "pay",
            "buy",
            "confirm",
            "password",
            "log in",
            "sign in",
            "close",
            "remove",
            "uninstall",
            "reset",
        ]
        .iter()
        .any(|fragment| label.contains(fragment))
}

async fn local(assistant: &Assistant, input: &str) -> Result<Value, String> {
    let command = input.trim().trim_end_matches(['。', '！', '.', '!']).trim();
    if matches!(command, "停止" | "停一下" | "stop") {
        assistant.stop();
        return Ok(json!({"description":"已停止接收动作"}));
    }
    let intent = assistant.clear_proposal();
    let Some((kind, name, down)) = parse_command(input) else {
        return Ok(json!({"unrecognized": true}));
    };
    if name.is_empty() && kind != "scroll" {
        return Err("请提供控件名称或要写入的内容".into());
    }
    propose_local_action(assistant, intent, kind, name, down).await
}

// Match a complete request. A longer instruction with a condition must not
// execute just its first verb.
fn parse_command(text: &str) -> Option<(&'static str, &str, bool)> {
    let text = text.trim();
    let text = [
        "麻烦你",
        "麻烦",
        "可以帮我",
        "请你",
        "请",
        "能不能",
        "能帮我",
    ]
    .into_iter()
    .find_map(|prefix| text.strip_prefix(prefix))
    .unwrap_or(text)
    .trim_start()
    .trim_start_matches("帮我")
    .trim_start();
    let scroll = text
        .trim_end_matches(['。', '！', '.', '!', '？', '?'])
        .trim_end_matches(['吗', '吧']);
    let scroll = scroll.strip_suffix("一下").unwrap_or(scroll).trim();
    match scroll {
        "向下滚动" | "往下滚动" | "向下滚" | "往下滚" | "向下翻" | "往下翻" | "向下翻一页"
        | "往下翻一页" | "往下翻1页" | "下翻一页" | "滚动一页" | "向下滚动一页"
        | "往下滚动一页" | "scroll down" => return Some(("scroll", "", true)),
        "向上滚动" | "往上滚动" | "向上滚" | "往上滚" | "向上翻" | "往上翻" | "向上翻一页"
        | "往上翻一页" | "往上翻1页" | "上翻一页" | "向上滚动一页" | "往上滚动一页"
        | "scroll up" => return Some(("scroll", "", false)),
        _ => {}
    }
    for (kind, prefixes) in [
        (
            "invoke",
            &["点击一下", "点一下", "点击", "按一下", "点开", "click "][..],
        ),
        ("set_text", &["写入", "输入", "write "][..]),
        (
            "point",
            &["指出", "找到", "找一下", "标出", "point to "][..],
        ),
    ] {
        if let Some(name) = prefixes
            .iter()
            .find_map(|prefix| text.strip_prefix(*prefix))
        {
            let name = name.trim();
            let name = if kind == "set_text" {
                name
            } else {
                name.trim_end_matches(['。', '！', '.', '!']).trim_end()
            };
            let name = if kind == "invoke" {
                name.strip_prefix("计算器的").unwrap_or(name)
            } else {
                name
            };
            return Some((kind, name, true));
        }
    }
    None
}

#[test]
fn voice_commands_preserve_payloads_and_require_a_complete_match() {
    assert_eq!(
        parse_command("请帮我往下翻一页。"),
        Some(("scroll", "", true))
    );
    assert_eq!(
        parse_command("麻烦你向上滚动一下"),
        Some(("scroll", "", false))
    );
    assert_eq!(
        parse_command("点一下计算器的等号"),
        Some(("invoke", "等号", true))
    );
    assert_eq!(
        parse_command("帮我输入 请帮我点击"),
        Some(("set_text", "请帮我点击", true))
    );
    assert_eq!(
        parse_command("输入 Hello!"),
        Some(("set_text", "Hello!", true))
    );
    assert_eq!(
        parse_command("帮我写入 检查完成。"),
        Some(("set_text", "检查完成。", true))
    );
    assert_eq!(parse_command("找到保存。"), Some(("point", "保存", true)));
    assert_eq!(parse_command("下一页"), None);
    assert_eq!(parse_command("上一页"), None);
    assert_eq!(parse_command("往下翻两页，找到报错就停"), None);
    assert_eq!(parse_command("不要点击等号"), None);
}

async fn propose_local_action(
    assistant: &Assistant,
    intent: u64,
    kind: &str,
    name: &str,
    down: bool,
) -> Result<Value, String> {
    let inspection = inspect(assistant, intent).await?;
    let controls = inspection.controls;
    let mut matching = controls.iter().enumerate().filter(|(_, control)| {
        if kind == "scroll" {
            matches_scroll_control(name, &control.name, &control.actions)
        } else if kind == "set_text" {
            control.actions.contains(&"set_text")
        } else {
            let label = control.name.trim();
            label.eq_ignore_ascii_case(name)
                || (matches!(name, "等号" | "等于")
                    && matches!(label, "等于" | "等号" | "=" | "Equals"))
        }
    });
    let (index, _) = matching.next().ok_or("没有找到匹配的可见控件")?;
    if matching.next().is_some() {
        return Err("找到多个匹配控件，请从列表选择".into());
    }
    propose(
        assistant,
        Action {
            kind: kind.into(),
            index,
            text: if kind == "set_text" {
                name.into()
            } else {
                String::new()
            },
            down,
        },
        intent,
        Some(&inspection.id),
    )
}

fn matches_scroll_control(name: &str, label: &str, actions: &[&str]) -> bool {
    actions.contains(&"scroll") && (name.is_empty() || label.trim().eq_ignore_ascii_case(name))
}

#[cfg(test)]
#[test]
fn named_scroll_matches_only_the_requested_scrollable_control() {
    assert!(matches_scroll_control("Results", " Results ", &["scroll"]));
    assert!(!matches_scroll_control("Results", "Sidebar", &["scroll"]));
    assert!(!matches_scroll_control("Results", "Results", &["invoke"]));
    assert!(matches_scroll_control("", "Sidebar", &["scroll"]));
}

async fn execute(assistant: Assistant, id: String, focus: bool) -> Result<String, String> {
    let (session, proposal, intent) = {
        let mut state = assistant.0.lock().unwrap();
        if state.executing {
            return Err("上一个动作还在收尾".into());
        }
        if !state.stop_registered {
            return Err("停止快捷键不可用，无法执行操作".into());
        }
        let session = state.active.clone().ok_or("窗口授权已经结束")?;
        let proposal = state.proposal.as_ref().ok_or("没有待确认的动作")?;
        if id != proposal.id
            || proposal.created.elapsed() > ACTION_LIFETIME
            || proposal.session != session.id
        {
            return Err("待确认动作已失效".into());
        }
        let proposal = state.proposal.take().unwrap();
        state.executing = true;
        (session, proposal, state.intent)
    };
    worker(move || {
        if focus {
            if let Err(error) = assistant
                .check(&session)
                .and_then(|_| session.target.focus())
            {
                let mut state = assistant.0.lock().unwrap();
                state.executing = false;
                if state.intent == intent && !session.stop.is_cancelled() {
                    state.proposal = Some(proposal);
                }
                return Err(error);
            }
        }
        let result = {
            let action = &proposal.action;
            windows_native::perform(
                &session.target,
                &proposal.control,
                &action.kind,
                &action.text,
                action.down,
                || {
                    if session.target.rect()? != session.rect || !session.target.foreground() {
                        return Err("动作已取消或窗口状态已变化".into());
                    }
                    let state = assistant.0.lock().unwrap();
                    if state
                        .active
                        .as_ref()
                        .is_none_or(|active| active.id != session.id)
                        || state.intent != intent
                        || session.stop.is_cancelled()
                        || !session.frames.observed()
                        || !session.target.foreground()
                    {
                        return Err("动作已取消或窗口状态已变化".into());
                    }
                    Ok(())
                },
            )
        };
        assistant.0.lock().unwrap().executing = false;
        result
    })
    .await
}
