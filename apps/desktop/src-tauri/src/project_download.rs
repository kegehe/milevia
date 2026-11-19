use std::{
    collections::HashMap,
    future::Future,
    io::ErrorKind,
    path::{Path, PathBuf},
    sync::Mutex,
    time::{Duration, Instant},
};

use reqwest::{Client, Response};
use serde::{Deserialize, Serialize};
use tauri::{ipc::Channel, AppHandle, State, WebviewWindow};
use tauri_plugin_dialog::DialogExt;
use tokio::io::AsyncWriteExt;
use tokio_util::sync::CancellationToken;
use url::Url;

#[cfg(windows)]
mod drag;
#[cfg(test)]
mod tests;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct DownloadRequest {
    project_id: String,
    conversation_id: Option<String>,
    workspace_id: String,
    path: String,
    is_dir: bool,
}

impl DownloadRequest {
    fn name(&self) -> Result<&str, String> {
        let name = self.path.rsplit('/').next().unwrap_or_default();
        if name.is_empty() || name == "." || name == ".." || name.contains('\0') {
            return Err("下载路径无效。".into());
        }
        if self.is_dir && !valid_name(name) {
            return Err(format!("文件夹名称无法在本机保存：{name}"));
        }
        Ok(name)
    }
}

struct DownloadSource {
    request: DownloadRequest,
    base: Url,
    client: Client,
    token: String,
}

#[derive(Deserialize)]
struct DownloadPlan {
    name: String,
    entries: Vec<DownloadEntry>,
    skipped: usize,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct DownloadEntry {
    path: String,
    is_dir: bool,
    size: u64,
    #[serde(default)]
    version: String,
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct DownloadProgress {
    stage: &'static str,
    received: u64,
    total: u64,
    completed_files: usize,
    total_files: usize,
}

#[derive(Serialize)]
pub(super) struct DownloadResult {
    files: usize,
    skipped: usize,
}

#[derive(Default)]
pub(super) struct Downloads(Mutex<HashMap<String, CancellationToken>>);

const DOWNLOAD_CANCELLED: &str = "下载已取消。";
// Keep in sync with the control server's download-plan response limit.
const DOWNLOAD_PLAN_MAX_BYTES: usize = 32 << 20;
const DOWNLOAD_ERROR_MAX_BYTES: usize = 64 << 10;

#[derive(Debug, PartialEq, Eq)]
enum DownloadBodyError {
    TooLarge,
    Interrupted,
}

async fn read_bounded_body(
    mut response: Response,
    limit: usize,
) -> Result<Vec<u8>, DownloadBodyError> {
    if response
        .content_length()
        .is_some_and(|length| length > limit as u64)
    {
        return Err(DownloadBodyError::TooLarge);
    }
    let mut body = Vec::new();
    while let Some(chunk) = response
        .chunk()
        .await
        .map_err(|_| DownloadBodyError::Interrupted)?
    {
        if chunk.len() > limit - body.len() {
            return Err(DownloadBodyError::TooLarge);
        }
        body.extend_from_slice(&chunk);
    }
    Ok(body)
}

fn check_cancel(cancel: &CancellationToken) -> Result<(), String> {
    if cancel.is_cancelled() {
        return Err(DOWNLOAD_CANCELLED.into());
    }
    Ok(())
}

struct ActiveDownload<'a> {
    downloads: &'a Downloads,
    job_id: &'a str,
}

impl Drop for ActiveDownload<'_> {
    fn drop(&mut self) {
        if let Ok(mut downloads) = self.downloads.0.lock() {
            downloads.remove(self.job_id);
        }
    }
}

fn require_main(window: &WebviewWindow) -> Result<(), String> {
    if window.label() != "main" {
        return Err("请在主窗口下载项目文件。".into());
    }
    Ok(())
}

pub(super) fn sidecar_client_builder() -> reqwest::ClientBuilder {
    // The updater enables reqwest's rustls backend but initializes its provider on first use.
    let _ = rustls::crypto::ring::default_provider().install_default();
    Client::builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
}

impl DownloadSource {
    fn new(app: &AppHandle, request: DownloadRequest) -> Result<Self, String> {
        let (base, token) = super::sidecar_snapshot(app).ok_or("本地控制服务未就绪。")?;
        let base = Url::parse(&base).map_err(|_| "本地控制服务地址无效。")?;
        let client = sidecar_client_builder()
            .connect_timeout(Duration::from_secs(5))
            .read_timeout(Duration::from_secs(60))
            .build()
            .map_err(|_| "无法连接本地控制服务。")?;
        Ok(Self {
            request,
            base,
            client,
            token,
        })
    }

    async fn fetch(
        &self,
        action: &str,
        path: &str,
        version: Option<&str>,
        offset: u64,
    ) -> Result<Response, String> {
        let mut url = self.base.clone();
        url.path_segments_mut()
            .map_err(|_| "本地控制服务地址无效。")?
            .clear()
            .extend(["api", "projects", &self.request.project_id, "fs", action]);
        url.query_pairs_mut()
            .append_pair("workspaceId", &self.request.workspace_id)
            .append_pair(
                "conversationId",
                self.request.conversation_id.as_deref().unwrap_or_default(),
            )
            .append_pair("path", path);
        if let Some(version) = version {
            url.query_pairs_mut().append_pair("version", version);
        }
        let mut request = self
            .client
            .get(url)
            .header("X-Milevia-Session", &self.token);
        if offset > 0 {
            request = request.header(reqwest::header::RANGE, format!("bytes={offset}-"));
        }
        let response = request
            .send()
            .await
            .map_err(|_| "读取工作区失败，请检查连接后重试。")?;
        if !response.status().is_success() {
            let body: Option<serde_json::Value> =
                read_bounded_body(response, DOWNLOAD_ERROR_MAX_BYTES)
                    .await
                    .ok()
                    .and_then(|bytes| serde_json::from_slice(&bytes).ok());
            return Err(body
                .as_ref()
                .and_then(|value| value["error"].as_str())
                .unwrap_or("无法读取工作区中的文件或文件夹。")
                .to_owned());
        }
        Ok(response)
    }

    async fn plan(&self) -> Result<DownloadPlan, String> {
        let source_name = self.request.name()?;
        let response = self
            .fetch("download-plan", &self.request.path, None, 0)
            .await?;
        let body = read_bounded_body(response, DOWNLOAD_PLAN_MAX_BYTES)
            .await
            .map_err(|error| match error {
                DownloadBodyError::TooLarge => "文件夹清单过大，请分批下载。",
                DownloadBodyError::Interrupted => "读取下载清单失败，请检查连接后重试。",
            })?;
        let plan: DownloadPlan =
            serde_json::from_slice(&body).map_err(|_| "本地控制服务返回的下载清单无效。")?;
        if plan.name != source_name
            || !matches!(plan.entries.first(), Some(root) if root.path.is_empty() && root.is_dir == self.request.is_dir)
            || (!self.request.is_dir && plan.entries.len() != 1)
        {
            return Err("条目已变化，请刷新文件树后重试。".into());
        }
        if plan
            .entries
            .iter()
            .any(|entry| !entry.is_dir && entry.version.is_empty())
        {
            return Err("本地控制服务返回的下载清单无效。".into());
        }
        for entry in plan.entries.iter().skip(1) {
            if !entry.path.split('/').all(valid_name) {
                return Err(format!("文件名无法在本机保存：{}", entry.path));
            }
        }
        if let Some(path) = colliding_path(&plan.entries[1..]) {
            return Err(format!("文件夹包含同名的条目：{path}"));
        }
        Ok(plan)
    }

    async fn open_file(&self, entry: &DownloadEntry, offset: u64) -> Result<Response, String> {
        let path = if entry.path.is_empty() {
            self.request.path.clone()
        } else {
            format!("{}/{}", self.request.path, entry.path)
        };
        let response = self
            .fetch("download-item", &path, Some(&entry.version), offset)
            .await?;
        let correct_range = if offset == 0 {
            response.status() == reqwest::StatusCode::OK
        } else {
            let expected = format!("bytes {}-{}/{}", offset, entry.size - 1, entry.size);
            response.status() == reqwest::StatusCode::PARTIAL_CONTENT
                && response
                    .headers()
                    .get(reqwest::header::CONTENT_RANGE)
                    .and_then(|value| value.to_str().ok())
                    == Some(expected.as_str())
        };
        if !correct_range || response.content_length() != Some(entry.size - offset) {
            return Err(format!("文件大小已变化，请重新下载：{path}"));
        }
        Ok(response)
    }

    async fn copy_file(
        &self,
        entry: &DownloadEntry,
        output: &mut tokio::fs::File,
        cancel: &CancellationToken,
        mut progress: impl FnMut(u64),
    ) -> Result<(), String> {
        let transfer = async {
            let mut response = tokio::select! {
                biased;
                _ = cancel.cancelled() => return Err(DOWNLOAD_CANCELLED.into()),
                result = self.open_file(entry, 0) => result?,
            };
            let mut received = 0;
            loop {
                let chunk = tokio::select! {
                    biased;
                    _ = cancel.cancelled() => return Err(DOWNLOAD_CANCELLED.into()),
                    result = response.chunk() => result.map_err(|_| "文件传输中断，请重试。")?,
                };
                let Some(chunk) = chunk else { break };
                output.write_all(&chunk).await.map_err(local_error)?;
                let size = chunk.len() as u64;
                received += size;
                progress(size);
            }
            if received != entry.size {
                return Err("文件传输不完整，请重试。".into());
            }
            Ok(())
        }
        .await;
        // Even on cancellation, wait for Tokio's last buffered disk write before removing staging.
        let flushed = output.flush().await.map_err(local_error);
        transfer.and(flushed)
    }
}

#[cfg(windows)]
fn colliding_path(entries: &[DownloadEntry]) -> Option<&str> {
    use std::cmp::Ordering;
    use windows::Win32::Globalization::{CompareStringOrdinal, CSTR_EQUAL};

    let mut paths: Vec<_> = entries
        .iter()
        .map(|entry| {
            (
                entry.path.encode_utf16().collect::<Vec<_>>(),
                entry.path.as_str(),
            )
        })
        .collect();
    let compare = |left: &[u16], right: &[u16]| {
        let ordering = unsafe { CompareStringOrdinal(left, right, true) };
        if ordering.0 == 0 {
            left.cmp(right)
        } else {
            ordering.0.cmp(&CSTR_EQUAL.0)
        }
    };
    paths.sort_unstable_by(|left, right| compare(&left.0, &right.0));
    paths
        .windows(2)
        .find(|pair| compare(&pair[0].0, &pair[1].0) == Ordering::Equal)
        .map(|pair| pair[1].1)
}

#[cfg(not(windows))]
fn colliding_path(entries: &[DownloadEntry]) -> Option<&str> {
    let mut seen = std::collections::HashSet::new();
    entries
        .iter()
        .map(|entry| entry.path.as_str())
        .find(|path| !seen.insert(*path))
}

fn valid_name(name: &str) -> bool {
    if name.is_empty() || name.ends_with([' ', '.']) || name.chars().any(invalid_name_char) {
        return false;
    }
    let stem = name
        .split('.')
        .next()
        .unwrap_or_default()
        .trim_end()
        .to_ascii_uppercase();
    !matches!(
        stem.as_str(),
        "CON" | "PRN" | "AUX" | "NUL" | "CONIN$" | "CONOUT$"
    ) && !["COM", "LPT"].iter().any(|prefix| {
        matches!(
            stem.strip_prefix(prefix),
            Some("0" | "1" | "2" | "3" | "4" | "5" | "6" | "7" | "8" | "9" | "¹" | "²" | "³")
        )
    })
}

fn invalid_name_char(ch: char) -> bool {
    ch < '\u{20}' || "\\/:*?\"<>|".contains(ch)
}

fn suggested_file_name(source: &str) -> String {
    if valid_name(source) {
        return source.into();
    }
    let mut name: String = source
        .chars()
        .map(|ch| if invalid_name_char(ch) { '_' } else { ch })
        .collect();
    name.truncate(name.trim_end_matches([' ', '.']).len());
    if name.is_empty() {
        return "下载文件".into();
    }
    if !valid_name(&name) {
        name.insert(0, '_');
    }
    name
}

fn local_error(error: std::io::Error) -> String {
    format!("无法写入本机：{error}")
}

enum Target {
    File {
        path: PathBuf,
        existing: Option<ExistingTarget>,
    },
    Directory(PathBuf),
}

impl Target {
    fn chosen(path: PathBuf, name: &str, is_dir: bool) -> Result<Self, String> {
        if is_dir {
            let target = path.canonicalize().map_err(local_error)?.join(name);
            ensure_new_directory(&target)?;
            return Ok(Self::Directory(target));
        }
        let name = path
            .file_name()
            .filter(|name| name.to_str().is_some_and(valid_name))
            .ok_or("保存文件名无效。")?;
        let parent = path.parent().ok_or("下载位置无效。")?;
        let path = parent.canonicalize().map_err(local_error)?.join(name);
        let existing = existing_target(&path)?;
        Ok(Self::File { path, existing })
    }
}

fn ensure_new_directory(target: &Path) -> Result<(), String> {
    match target.symlink_metadata() {
        Ok(_) => Err("目标位置已有同名文件或文件夹，请选择其他位置。".into()),
        Err(err) if err.kind() == ErrorKind::NotFound => Ok(()),
        Err(err) => Err(local_error(err)),
    }
}

fn check_file_target(path: &Path, expected: Option<&ExistingTarget>) -> Result<(), String> {
    if existing_target(path)?.as_ref() != expected {
        return Err("保存位置的文件已发生变化，请重新选择保存位置。".into());
    }
    Ok(())
}

async fn select_target(
    window: WebviewWindow,
    name: String,
    is_dir: bool,
) -> Result<Option<Target>, String> {
    tauri::async_runtime::spawn_blocking(move || {
        let dialog = window.dialog().file().set_parent(&window);
        let target = if is_dir {
            dialog.set_title("选择下载位置").blocking_pick_folder()
        } else {
            dialog
                .set_title("另存为")
                .set_file_name(&suggested_file_name(&name))
                .blocking_save_file()
        };
        let Some(target) = target else {
            return Ok(None);
        };
        let target = target.into_path().map_err(|_| "下载位置无效。")?;
        Target::chosen(target, &name, is_dir).map(Some)
    })
    .await
    .map_err(|_| "无法打开系统保存对话框。")?
}

fn send_progress(progress: &Channel<DownloadProgress>, counter: &DownloadProgress) {
    let _ = progress.send(counter.clone());
}

async fn save_plan(
    source: &DownloadSource,
    plan: &DownloadPlan,
    target: Target,
    progress: &Channel<DownloadProgress>,
    mut counter: DownloadProgress,
    cancel: &CancellationToken,
) -> Result<DownloadResult, String> {
    check_cancel(cancel)?;
    counter.stage = "transferring";
    send_progress(progress, &counter);
    let mut last_update = Instant::now();
    match target {
        Target::File { path, existing } => {
            let parent = path.parent().ok_or("下载位置无效。")?;
            check_file_target(&path, existing.as_ref())?;
            let stage = tempfile::Builder::new()
                .prefix(".milevia-download-")
                .tempfile_in(parent)
                .map_err(local_error)?;
            let mut output = tokio::fs::File::from_std(stage.reopen().map_err(local_error)?);
            source
                .copy_file(&plan.entries[0], &mut output, cancel, |size| {
                    record_bytes(progress, &mut counter, &mut last_update, size);
                })
                .await?;
            drop(output);
            check_cancel(cancel)?;
            if existing.is_some() {
                check_file_target(&path, existing.as_ref())?;
                check_cancel(cancel)?;
                stage.persist(path)
            } else {
                stage.persist_noclobber(path)
            }
            .map_err(|err| local_error(err.error))?;
        }
        Target::Directory(target) => {
            let parent = target.parent().ok_or("下载位置无效。")?;
            ensure_new_directory(&target)?;
            let temporary = tempfile::Builder::new()
                .prefix(".milevia-download-")
                .tempdir_in(parent)
                .map_err(local_error)?;
            let root = temporary.path().join("folder");
            tokio::fs::create_dir(&root).await.map_err(local_error)?;
            for entry in plan.entries.iter().skip(1) {
                check_cancel(cancel)?;
                let destination = entry
                    .path
                    .split('/')
                    .fold(root.clone(), |path, part| path.join(part));
                if entry.is_dir {
                    tokio::fs::create_dir(&destination)
                        .await
                        .map_err(local_error)?;
                } else {
                    let mut output = tokio::fs::OpenOptions::new()
                        .write(true)
                        .create_new(true)
                        .open(destination)
                        .await
                        .map_err(local_error)?;
                    source
                        .copy_file(entry, &mut output, cancel, |size| {
                            record_bytes(progress, &mut counter, &mut last_update, size);
                        })
                        .await?;
                    counter.completed_files += 1;
                    record_bytes(progress, &mut counter, &mut last_update, 0);
                }
            }
            check_cancel(cancel)?;
            move_directory_no_replace(&root, &target)?;
        }
    }
    Ok(DownloadResult {
        files: counter.total_files,
        skipped: plan.skipped,
    })
}

#[derive(PartialEq, Eq)]
struct ExistingTarget {
    size: u64,
    modified: std::time::SystemTime,
    created: Option<std::time::SystemTime>,
    file_id: Option<TargetFileId>,
}

type TargetFileId = (u64, [u8; 16]);

fn existing_target(target: &Path) -> Result<Option<ExistingTarget>, String> {
    #[cfg(windows)]
    let opened = opened_target(target);
    #[cfg(not(windows))]
    let opened = target.symlink_metadata().map(|info| (info, None));
    let (info, file_id) = match opened {
        Ok((info, file_id)) if info.is_file() => (info, file_id),
        Ok(_) => return Err("保存位置已有同名文件夹或链接。".into()),
        Err(err) if err.kind() == ErrorKind::NotFound => return Ok(None),
        Err(err) => return Err(local_error(err)),
    };
    Ok(Some(ExistingTarget {
        size: info.len(),
        modified: info.modified().map_err(local_error)?,
        created: info.created().ok(),
        file_id,
    }))
}

#[cfg(windows)]
fn opened_target(target: &Path) -> std::io::Result<(std::fs::Metadata, Option<TargetFileId>)> {
    use std::os::windows::{fs::OpenOptionsExt, io::AsRawHandle};
    use windows::Win32::{
        Foundation::HANDLE,
        Storage::FileSystem::{
            FileIdInfo, GetFileInformationByHandle, GetFileInformationByHandleEx,
            BY_HANDLE_FILE_INFORMATION, FILE_FLAG_BACKUP_SEMANTICS, FILE_FLAG_OPEN_REPARSE_POINT,
            FILE_ID_INFO, FILE_READ_ATTRIBUTES,
        },
    };

    let file = std::fs::OpenOptions::new()
        .access_mode(FILE_READ_ATTRIBUTES.0)
        .custom_flags((FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS).0)
        .open(target)?;
    let metadata = file.metadata()?;
    let handle = HANDLE(file.as_raw_handle());
    // ReFS can use a 128-bit identifier. Retain the older identity on servers
    // and volumes that do not provide FileIdInfo.
    let mut full_id = FILE_ID_INFO::default();
    let queried = unsafe {
        GetFileInformationByHandleEx(
            handle,
            FileIdInfo,
            (&mut full_id as *mut FILE_ID_INFO).cast(),
            std::mem::size_of::<FILE_ID_INFO>() as u32,
        )
    };
    if queried.is_ok() && full_id.FileId.Identifier != [0; 16] {
        return Ok((
            metadata,
            Some((full_id.VolumeSerialNumber, full_id.FileId.Identifier)),
        ));
    }
    let mut info = BY_HANDLE_FILE_INFORMATION::default();
    let file_id = unsafe { GetFileInformationByHandle(handle, &mut info) }
        .ok()
        .and_then(|()| {
            let index = (u64::from(info.nFileIndexHigh) << 32) | u64::from(info.nFileIndexLow);
            (index != 0).then_some((
                u64::from(info.dwVolumeSerialNumber),
                u128::from(index).to_le_bytes(),
            ))
        });
    Ok((metadata, file_id))
}

fn record_bytes(
    progress: &Channel<DownloadProgress>,
    counter: &mut DownloadProgress,
    last_update: &mut Instant,
    size: u64,
) {
    counter.received += size;
    if last_update.elapsed() >= Duration::from_millis(120) {
        send_progress(progress, counter);
        *last_update = Instant::now();
    }
}

#[cfg(windows)]
fn move_directory_no_replace(source: &Path, target: &Path) -> Result<(), String> {
    use std::os::windows::ffi::OsStrExt;
    use windows::{
        core::PCWSTR,
        Win32::Storage::FileSystem::{MoveFileExW, MOVE_FILE_FLAGS},
    };
    let source: Vec<u16> = source.as_os_str().encode_wide().chain([0]).collect();
    let target: Vec<u16> = target.as_os_str().encode_wide().chain([0]).collect();
    unsafe {
        MoveFileExW(
            PCWSTR(source.as_ptr()),
            PCWSTR(target.as_ptr()),
            MOVE_FILE_FLAGS(0),
        )
    }
    .map_err(|err| format!("无法保存文件夹：{err}"))
}

#[cfg(not(windows))]
fn move_directory_no_replace(source: &Path, target: &Path) -> Result<(), String> {
    if target.exists() {
        return Err("目标位置已有同名文件或文件夹，请选择其他位置。".into());
    }
    std::fs::rename(source, target).map_err(local_error)
}

async fn download_with_target(
    source: &DownloadSource,
    select: impl Future<Output = Result<Option<Target>, String>>,
    progress: &Channel<DownloadProgress>,
    cancel: &CancellationToken,
) -> Result<Option<DownloadResult>, String> {
    check_cancel(cancel)?;
    let mut counter = DownloadProgress {
        stage: "selecting",
        received: 0,
        total: 0,
        completed_files: 0,
        total_files: 0,
    };
    send_progress(progress, &counter);
    let Some(target) = select.await? else {
        return Ok(None);
    };
    check_cancel(cancel)?;
    counter.stage = "preparing";
    send_progress(progress, &counter);
    let plan = tokio::select! {
        biased;
        _ = cancel.cancelled() => return Err(DOWNLOAD_CANCELLED.into()),
        result = source.plan() => result?,
    };
    for item in plan.entries.iter().filter(|item| !item.is_dir) {
        counter.total_files += 1;
        counter.total = counter
            .total
            .checked_add(item.size)
            .ok_or("下载内容过大。")?;
    }
    save_plan(source, &plan, target, progress, counter, cancel)
        .await
        .map(Some)
}

#[tauri::command]
pub(super) async fn download_project_entry(
    app: AppHandle,
    window: WebviewWindow,
    downloads: State<'_, Downloads>,
    request: DownloadRequest,
    job_id: String,
    progress: Channel<DownloadProgress>,
) -> Result<Option<DownloadResult>, String> {
    require_main(&window)?;
    let cancel = CancellationToken::new();
    {
        let mut active = downloads.0.lock().map_err(|_| "下载服务暂不可用。")?;
        if active.contains_key(&job_id) {
            return Err("这项下载已在进行中。".into());
        }
        active.insert(job_id.clone(), cancel.clone());
    }
    let _active = ActiveDownload {
        downloads: &downloads,
        job_id: &job_id,
    };
    let name = request.name()?.to_owned();
    let is_dir = request.is_dir;
    let source = DownloadSource::new(&app, request)?;
    download_with_target(
        &source,
        select_target(window, name, is_dir),
        &progress,
        &cancel,
    )
    .await
}

#[tauri::command]
pub(super) fn cancel_project_download(
    window: WebviewWindow,
    downloads: State<'_, Downloads>,
    job_id: String,
) -> Result<(), String> {
    require_main(&window)?;
    if let Some(cancel) = downloads
        .0
        .lock()
        .map_err(|_| "下载服务暂不可用。")?
        .get(&job_id)
    {
        cancel.cancel();
    }
    Ok(())
}

#[tauri::command]
pub(super) async fn drag_project_entry(
    app: AppHandle,
    window: WebviewWindow,
    request: DownloadRequest,
    gesture_ended: Channel<()>,
) -> Result<(), String> {
    require_main(&window)?;
    #[cfg(windows)]
    return drag::start(
        window,
        std::sync::Arc::new(DownloadSource::new(&app, request)?),
        gesture_ended,
    )
    .await;
    #[cfg(not(windows))]
    {
        let _ = (app, request, gesture_ended);
        Err("当前系统不支持拖出下载。".into())
    }
}
