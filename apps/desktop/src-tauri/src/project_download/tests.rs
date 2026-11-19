use std::{
    io::{BufRead, BufReader, Read, Write},
    net::{TcpListener, TcpStream},
    thread,
};

use super::*;

fn entry(path: &str, size: u64) -> DownloadEntry {
    DownloadEntry {
        path: path.into(),
        is_dir: false,
        size,
        version: "fixture-version".into(),
    }
}

fn accept_request(listener: &TcpListener) -> TcpStream {
    let (socket, _) = listener.accept().unwrap();
    socket
        .set_read_timeout(Some(Duration::from_secs(5)))
        .unwrap();
    let mut reader = BufReader::new(&socket);
    let mut line = String::new();
    loop {
        line.clear();
        if reader.read_line(&mut line).unwrap() == 0 || line == "\r\n" {
            break;
        }
    }
    socket
}

pub(super) fn fixture_source(listener: &TcpListener, path: &str, is_dir: bool) -> DownloadSource {
    DownloadSource {
        request: DownloadRequest {
            project_id: "fixture".into(),
            workspace_id: "local".into(),
            conversation_id: None,
            path: path.into(),
            is_dir,
        },
        base: format!("http://{}", listener.local_addr().unwrap())
            .parse()
            .unwrap(),
        client: sidecar_client_builder()
            .timeout(Duration::from_secs(5))
            .build()
            .unwrap(),
        token: "fixture".into(),
    }
}

fn fixture_progress(total: u64) -> DownloadProgress {
    DownloadProgress {
        stage: "transferring",
        received: 0,
        total,
        completed_files: 0,
        total_files: 1,
    }
}

pub(super) fn write_file_plan(socket: &mut TcpStream, name: &str) {
    let body = serde_json::json!({
        "name": name,
        "skipped": 0,
        "entries": [{ "path": "", "isDir": false, "size": 5, "version": "fixture-version" }],
    })
    .to_string();
    write!(
        socket,
        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    )
    .unwrap();
}

#[test]
fn download_response_budget_handles_length_and_chunked_bodies() {
    let fixtures: [(&[u8], Result<Vec<u8>, DownloadBodyError>); 3] = [
        (
            b"HTTP/1.1 200 OK\r\nContent-Length: 9\r\nConnection: close\r\n\r\n123456789",
            Err(DownloadBodyError::TooLarge),
        ),
        (
            b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n4\r\nabcd\r\n5\r\nefghi\r\n0\r\n\r\n",
            Err(DownloadBodyError::TooLarge),
        ),
        (
            b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n4\r\nabcd\r\n4\r\nefgh\r\n0\r\n\r\n",
            Ok(b"abcdefgh".to_vec()),
        ),
    ];
    for (bytes, expected) in fixtures {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let source = fixture_source(&listener, "files", true);
        let server = thread::spawn(move || accept_request(&listener).write_all(bytes).unwrap());
        let result = tauri::async_runtime::block_on(async {
            let response = source
                .fetch("download-plan", "files", None, 0)
                .await
                .unwrap();
            read_bounded_body(response, 8).await
        });
        server.join().unwrap();
        assert_eq!(result, expected);
    }
}

#[cfg(windows)]
#[test]
fn matches_windows_filename_comparisons() {
    let distinct = [entry("Straße.txt", 0), entry("STRASSE.txt", 0)];
    assert!(colliding_path(&distinct).is_none());
    let colliding = [entry("NESTED/Ä.txt", 0), entry("nested/ä.TXT", 0)];
    assert!(colliding_path(&colliding).is_some());
}

#[test]
fn save_as_suggests_a_usable_windows_file_name() {
    for (source, expected) in [
        ("资料.txt", "资料.txt"),
        (r"report:2026\draft?.txt ", "report_2026_draft_.txt"),
        ("NUL.txt", "_NUL.txt"),
        (".. ", "下载文件"),
    ] {
        let suggested = suggested_file_name(source);
        assert_eq!(suggested, expected);
        assert!(valid_name(&suggested));
    }
}

#[test]
fn single_file_plan_preserves_the_original_sftp_name() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let name = r"report:2026\draft?.txt";
    let source = fixture_source(&listener, &format!("reports/{name}"), false);
    let server = thread::spawn(move || {
        let mut socket = accept_request(&listener);
        write_file_plan(&mut socket, name);
    });
    let plan = tauri::async_runtime::block_on(source.plan()).ok().unwrap();
    server.join().unwrap();
    assert_eq!(plan.name, name);
    assert!(!valid_name(&plan.name));
}

#[cfg(windows)]
#[test]
fn detects_a_replacement_with_the_same_size_and_timestamps() {
    use std::{
        fs::{FileTimes, OpenOptions},
        os::windows::fs::FileTimesExt,
    };
    let folder = tempfile::tempdir().unwrap();
    let target = folder.path().join("target.bin");
    let replacement = folder.path().join("replacement.bin");
    std::fs::write(&target, b"old").unwrap();
    std::fs::write(&replacement, b"new").unwrap();
    let before = existing_target(&target).unwrap().unwrap();
    let times = FileTimes::new()
        .set_modified(before.modified)
        .set_created(before.created.unwrap());
    OpenOptions::new()
        .write(true)
        .open(&replacement)
        .unwrap()
        .set_times(times)
        .unwrap();
    std::fs::rename(&target, folder.path().join("original.bin")).unwrap();
    std::fs::rename(&replacement, &target).unwrap();
    let after = existing_target(&target).unwrap().unwrap();
    assert_eq!(before.size, after.size);
    assert_eq!(before.modified, after.modified);
    assert_eq!(before.created, after.created);
    assert!(before.file_id.is_some());
    assert_ne!(before.file_id, after.file_id);
    assert!(before != after);
    assert!(existing_target(folder.path()).is_err());
    let alias = folder.path().join("alias.bin");
    if std::os::windows::fs::symlink_file(&target, &alias).is_ok() {
        assert!(existing_target(&alias).is_err());
    }
}

#[test]
fn save_keeps_a_target_changed_during_transfer() {
    let folder = tempfile::tempdir().unwrap();
    let target = folder.path().join("target.bin");
    std::fs::write(&target, b"previous").unwrap();
    let selected = Target::chosen(target.clone(), "source.bin", false).unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let source = fixture_source(&listener, "source.bin", false);
    let changed = target.clone();
    let sidecar = thread::spawn(move || {
        let mut socket = accept_request(&listener);
        std::fs::write(changed, b"edited during download").unwrap();
        socket
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 3\r\nConnection: close\r\n\r\nnew")
            .unwrap();
    });
    let plan = DownloadPlan {
        name: "source.bin".into(),
        entries: vec![entry("", 3)],
        skipped: 0,
    };
    let progress = Channel::new(|_| Ok(()));
    let result = tauri::async_runtime::block_on(save_plan(
        &source,
        &plan,
        selected,
        &progress,
        fixture_progress(3),
        &CancellationToken::new(),
    ));
    sidecar.join().unwrap();
    assert_eq!(
        result.err().as_deref(),
        Some("保存位置的文件已发生变化，请重新选择保存位置。")
    );
    assert_eq!(std::fs::read(&target).unwrap(), b"edited during download");
    assert_eq!(std::fs::read_dir(folder.path()).unwrap().count(), 1);
}

#[test]
fn closing_the_save_dialog_does_not_request_a_plan() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.set_nonblocking(true).unwrap();
    let source = fixture_source(&listener, "files", true);
    let result = tauri::async_runtime::block_on(download_with_target(
        &source,
        std::future::ready(Ok(None)),
        &Channel::new(|_| Ok(())),
        &CancellationToken::new(),
    ));
    assert!(matches!(result, Ok(None)));
    assert_eq!(listener.accept().unwrap_err().kind(), ErrorKind::WouldBlock);
}

#[test]
fn changed_target_during_plan_preparation_is_kept() {
    let folder = tempfile::tempdir().unwrap();
    let path = folder.path().join("target.bin");
    std::fs::write(&path, b"previous").unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let source = fixture_source(&listener, "source.bin", false);
    let to_change = path.clone();
    let server = thread::spawn(move || {
        let mut socket = accept_request(&listener);
        std::fs::write(to_change, b"edited while preparing").unwrap();
        write_file_plan(&mut socket, "source.bin");
    });
    let result = tauri::async_runtime::block_on(download_with_target(
        &source,
        async { Target::chosen(path.clone(), "source.bin", false).map(Some) },
        &Channel::new(|_| Ok(())),
        &CancellationToken::new(),
    ));
    server.join().unwrap();
    assert_eq!(
        result.err().as_deref(),
        Some("保存位置的文件已发生变化，请重新选择保存位置。")
    );
    assert_eq!(std::fs::read(path).unwrap(), b"edited while preparing");
    assert_eq!(std::fs::read_dir(folder.path()).unwrap().count(), 1);
}

#[test]
fn selected_file_path_receives_the_complete_download() {
    let folder = tempfile::tempdir().unwrap();
    let path = folder.path().join("target.bin");
    std::fs::write(&path, b"previous").unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let source = fixture_source(&listener, "source.bin", false);
    let server = thread::spawn(move || {
        let mut plan = accept_request(&listener);
        write_file_plan(&mut plan, "source.bin");
        drop(plan);
        let mut download = accept_request(&listener);
        download
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\ndraft")
            .unwrap();
    });
    let saved = tauri::async_runtime::block_on(download_with_target(
        &source,
        async { Target::chosen(path.clone(), "source.bin", false).map(Some) },
        &Channel::new(|_| Ok(())),
        &CancellationToken::new(),
    ))
    .unwrap()
    .unwrap();
    server.join().unwrap();
    assert_eq!(saved.files, 1);
    assert_eq!(std::fs::read(path).unwrap(), b"draft");
    assert_eq!(std::fs::read_dir(folder.path()).unwrap().count(), 1);
}

#[test]
fn cancellation_cleans_a_partially_written_directory() {
    let folder = tempfile::tempdir().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let source = fixture_source(&listener, "files", true);
    let sidecar = thread::spawn(move || {
        let mut socket = accept_request(&listener);
        socket
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 20\r\nConnection: close\r\n\r\npartial")
            .unwrap();
        let mut byte = [0];
        let _ = socket.read(&mut byte);
    });
    let plan = DownloadPlan {
        name: "files".into(),
        entries: vec![
            DownloadEntry {
                is_dir: true,
                ..entry("", 0)
            },
            entry("file.bin", 20),
        ],
        skipped: 0,
    };
    let cancel = CancellationToken::new();
    let progress = Channel::new(|_| Ok(()));
    let result = tauri::async_runtime::block_on(async {
        let save = save_plan(
            &source,
            &plan,
            Target::chosen(folder.path().into(), &plan.name, true).unwrap(),
            &progress,
            fixture_progress(20),
            &cancel,
        );
        let cancel_after_write = async {
            let deadline = Instant::now() + Duration::from_secs(3);
            loop {
                let wrote_bytes = folder
                    .path()
                    .read_dir()
                    .unwrap()
                    .filter_map(Result::ok)
                    .any(|dir| {
                        dir.path()
                            .join("folder/file.bin")
                            .metadata()
                            .is_ok_and(|file| file.len() > 0)
                    });
                if wrote_bytes {
                    break;
                }
                assert!(
                    Instant::now() < deadline,
                    "fixture bytes never reached staging"
                );
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
            cancel.cancel();
        };
        tokio::join!(save, cancel_after_write).0
    });
    sidecar.join().unwrap();
    assert_eq!(result.err().as_deref(), Some(DOWNLOAD_CANCELLED));
    assert_eq!(folder.path().read_dir().unwrap().count(), 0);
}
