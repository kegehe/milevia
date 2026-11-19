use std::{
    io::{BufRead, BufReader, Write},
    net::{TcpListener, TcpStream},
    os::windows::ffi::OsStrExt,
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc, Arc,
    },
    thread,
    time::{Duration, Instant},
};

use windows::{
    core::{w, Interface, PCWSTR},
    Win32::{
        Foundation::{HWND, LPARAM, LRESULT, POINTL, WPARAM},
        System::{
            Com::{IDataObject, STREAM_SEEK_SET},
            Ole::IDropTarget,
            SystemServices::MODIFIERKEYS_FLAGS,
        },
        UI::{
            Shell::{BHID_SFUIObject, IShellItem, SHCreateItemFromParsingName},
            WindowsAndMessaging::{
                CreateWindowExW, DestroyWindow, DispatchMessageW, PeekMessageW, PostMessageW,
                SetWindowLongPtrW, TranslateMessage, GWLP_WNDPROC, HWND_MESSAGE, MSG, PM_REMOVE,
                WINDOW_EX_STYLE, WINDOW_STYLE, WM_APP,
            },
        },
    },
};

use super::*;
use crate::project_download::{
    tests::{fixture_source, write_file_plan},
    DownloadEntry,
};

fn read_request(socket: &TcpStream) -> String {
    socket
        .set_read_timeout(Some(Duration::from_secs(5)))
        .unwrap();
    let mut reader = BufReader::new(socket);
    let mut headers = String::new();
    while reader.read_line(&mut headers).unwrap() > 2 {}
    headers
}

fn ready_file_drag(listener: &TcpListener) -> Arc<DragState> {
    let state =
        Arc::new(DragState::new(Arc::new(fixture_source(listener, "file.bin", false))).unwrap());
    state
        .plan
        .set(Ok(DownloadPlan {
            name: "file.bin".into(),
            skipped: 0,
            entries: vec![DownloadEntry {
                path: String::new(),
                is_dir: false,
                size: 4,
                version: "fixture-version".into(),
            }],
        }))
        .ok()
        .unwrap();
    let source: IDropSource = DropSource(state.clone()).into();
    assert_eq!(
        unsafe { source.QueryContinueDrag(false, MODIFIERKEYS_FLAGS(0)) },
        DRAGDROP_S_DROP
    );
    state
}

#[test]
fn waiting_for_a_slow_drag_plan_dispatches_window_messages() {
    static DISPATCHED: AtomicBool = AtomicBool::new(false);
    const PROBE_MESSAGE: u32 = WM_APP + 1;
    unsafe extern "system" fn window_proc(_: HWND, message: u32, _: WPARAM, _: LPARAM) -> LRESULT {
        if message == PROBE_MESSAGE {
            DISPATCHED.store(true, Ordering::Release);
        }
        LRESULT(0)
    }
    let _apartment = OleApartment::initialize().unwrap();
    let window = unsafe {
        CreateWindowExW(
            WINDOW_EX_STYLE(0),
            w!("STATIC"),
            w!(""),
            WINDOW_STYLE(0),
            0,
            0,
            0,
            0,
            Some(HWND_MESSAGE),
            None,
            None,
            None,
        )
    }
    .unwrap();
    unsafe { SetWindowLongPtrW(window, GWLP_WNDPROC, window_proc as *const () as isize) };
    DISPATCHED.store(false, Ordering::Release);
    unsafe { PostMessageW(Some(window), PROBE_MESSAGE, WPARAM(0), LPARAM(0)) }.unwrap();

    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let state =
        Arc::new(DragState::new(Arc::new(fixture_source(&listener, "file.bin", false))).unwrap());
    let server = thread::spawn(move || {
        let (mut socket, _) = listener.accept().unwrap();
        let _ = read_request(&socket);
        thread::sleep(Duration::from_millis(150));
        write_file_plan(&mut socket, "file.bin");
    });
    let pending = state.clone();
    tauri::async_runtime::spawn(async move {
        pending.prepare().await;
    });
    let result = state.ready().map(|plan| plan.name.clone());
    let dispatched = DISPATCHED.load(Ordering::Acquire);
    unsafe { DestroyWindow(window) }.unwrap();
    server.join().unwrap();
    assert_eq!(result.unwrap(), "file.bin");
    assert!(
        dispatched,
        "the window message must be handled before returning the file plan"
    );
    let cancelled = Arc::new(DragState::new(state.source.clone()).unwrap());
    unsafe {
        PostMessageW(
            None,
            WM_KEYDOWN,
            WPARAM(usize::from(VK_ESCAPE.0)),
            LPARAM(0),
        )
    }
    .unwrap();
    assert_eq!(cancelled.ready().err().unwrap().code(), E_ABORT);
    assert!(cancelled.closed.is_cancelled());
}

#[test]
fn failed_read_retries_from_the_original_offset() {
    let _apartment = OleApartment::initialize().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let state = ready_file_drag(&listener);
    let server = thread::spawn(move || {
        for attempt in 0..2 {
            let (mut socket, _) = listener.accept().unwrap();
            let headers = read_request(&socket);
            assert!(
                headers
                    .to_ascii_lowercase()
                    .contains("\r\nrange: bytes=1-\r\n"),
                "{headers}"
            );
            socket.write_all(b"HTTP/1.1 206 Partial Content\r\nContent-Range: bytes 1-3/4\r\nContent-Length: 3\r\nConnection: close\r\n\r\n").unwrap();
            socket
                .write_all(if attempt == 0 { &[1] } else { &[1, 2, 3] })
                .unwrap();
            if attempt == 0 {
                thread::sleep(Duration::from_millis(75));
            }
        }
    });
    let stream = stream::new(state.clone(), 0);
    unsafe { stream.Seek(1, STREAM_SEEK_SET, None) }.unwrap();
    let mut bytes = [0xffu8; 3];
    let mut count = 0;
    let result = unsafe { stream.Read(bytes.as_mut_ptr().cast(), 3, Some(&mut count)) };
    assert_eq!(result, STG_E_READFAULT);
    assert_eq!(count, 0);
    assert_eq!(
        bytes[0], 1,
        "the first response must have partially filled the buffer"
    );
    let result = unsafe { stream.Read(bytes.as_mut_ptr().cast(), 3, Some(&mut count)) };
    assert_eq!(result, S_OK);
    assert_eq!(count, 3);
    assert_eq!(bytes, [1, 2, 3]);
    assert!(state.source_error().is_some());
    let object: IDataObject = VirtualFiles {
        state: state.clone(),
        formats: Formats::new().unwrap(),
    }
    .into();
    let operation: IDataObjectAsyncCapability = object.cast().unwrap();
    unsafe { operation.EndOperation(S_OK, None, DROPEFFECT_COPY.0) }.unwrap();
    assert!(state.transfer_error().is_none());
    server.join().unwrap();
}

#[test]
fn ending_a_drag_interrupts_a_pending_stream_read() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let state = ready_file_drag(&listener);
    let (ready, reading) = mpsc::channel();
    let (release, done) = mpsc::channel();
    let server = thread::spawn(move || {
        let (mut socket, _) = listener.accept().unwrap();
        let _ = read_request(&socket);
        socket
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\n\x01")
            .unwrap();
        ready.send(()).unwrap();
        let _ = done.recv_timeout(Duration::from_secs(5));
    });
    let reader_state = state.clone();
    let (finished, result) = mpsc::channel();
    let reader = thread::spawn(move || {
        let _apartment = OleApartment::initialize().unwrap();
        let stream = stream::new(reader_state, 0);
        let mut bytes = [0u8; 4];
        let mut count = 0;
        let status = unsafe { stream.Read(bytes.as_mut_ptr().cast(), 4, Some(&mut count)) };
        finished.send((status, count)).unwrap();
    });
    reading.recv_timeout(Duration::from_secs(5)).unwrap();
    state.close();
    let status = result.recv_timeout(Duration::from_secs(2));
    let _ = release.send(());
    assert_eq!(status.unwrap(), (OLE_E_NOTRUNNING, 0));
    reader.join().unwrap();
    server.join().unwrap();
}

#[test]
fn releasing_the_last_data_object_reference_finishes_an_abandoned_copy() {
    let _apartment = OleApartment::initialize().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let state = ready_file_drag(&listener);
    let data: IDataObject = VirtualFiles {
        state: state.clone(),
        formats: Formats::new().unwrap(),
    }
    .into();
    let operation: IDataObjectAsyncCapability = data.cast().unwrap();
    unsafe { operation.StartOperation(None) }.unwrap();
    let retained_stream = stream::new(state.clone(), 0);
    drop(data);
    assert!(state.in_operation.load(Ordering::Acquire));
    drop(operation);
    tauri::async_runtime::block_on(async {
        tokio::time::timeout(Duration::from_secs(1), state.operation_ended.notified())
            .await
            .unwrap();
    });
    assert!(!state.in_operation.load(Ordering::Acquire));
    assert_eq!(
        state.transfer_error().as_deref(),
        Some("接收程序提前结束了拖放，下载已停止。")
    );
    let mut byte = 0u8;
    let mut count = 1;
    assert_eq!(
        unsafe { retained_stream.Read((&mut byte as *mut u8).cast(), 1, Some(&mut count)) },
        OLE_E_NOTRUNNING
    );
    assert_eq!(count, 0);
}

#[test]
fn async_drop_reports_the_receivers_failure_and_ignores_user_cancel() {
    let _apartment = OleApartment::initialize().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    for (status, read_error, expected) in [
        (
            COPYENGINE_E_DISK_FULL,
            false,
            Some("目标位置空间不足，无法完成拖出下载。"),
        ),
        (
            ERROR_DISK_FULL.to_hresult(),
            true,
            Some("目标位置空间不足，无法完成拖出下载。"),
        ),
        (STG_E_READFAULT, true, Some("source read failed")),
        (E_FAIL, false, Some("接收程序未能完成复制")),
        (COPYENGINE_E_USER_CANCELLED, true, None),
        (ERROR_CANCELLED.to_hresult(), false, None),
        (E_ABORT, false, None),
    ] {
        let state = ready_file_drag(&listener);
        if read_error {
            state.fail("source read failed".into());
        }
        let data: IDataObject = VirtualFiles {
            state: state.clone(),
            formats: Formats::new().unwrap(),
        }
        .into();
        let operation: IDataObjectAsyncCapability = data.cast().unwrap();
        unsafe { operation.StartOperation(None) }.unwrap();
        unsafe { operation.EndOperation(status, None, DROPEFFECT_NONE.0) }.unwrap();
        let actual = state.transfer_error();
        match expected {
            Some(expected) => assert!(
                actual
                    .as_deref()
                    .is_some_and(|error| error.starts_with(expected)),
                "{actual:?}"
            ),
            None => assert!(actual.is_none(), "{actual:?}"),
        }
    }
}

#[test]
fn empty_drag_file_is_checked_when_shell_requests_the_stream() {
    let _apartment = OleApartment::initialize().unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let state =
        Arc::new(DragState::new(Arc::new(fixture_source(&listener, "empty.bin", false))).unwrap());
    state
        .plan
        .set(Ok(DownloadPlan {
            name: "empty.bin".into(),
            skipped: 0,
            entries: vec![DownloadEntry {
                path: String::new(),
                is_dir: false,
                size: 0,
                version: "empty-version".into(),
            }],
        }))
        .ok()
        .unwrap();
    let drag: IDropSource = DropSource(state.clone()).into();
    assert_eq!(
        unsafe { drag.QueryContinueDrag(false, MODIFIERKEYS_FLAGS(0)) },
        DRAGDROP_S_DROP
    );
    let server = thread::spawn(move || {
        let (mut socket, _) = listener.accept().unwrap();
        let request = read_request(&socket);
        assert!(request.contains("path=empty.bin"));
        assert!(request.contains("version=empty-version"));
        let body = r#"{"error":"source changed"}"#;
        write!(
            socket,
            "HTTP/1.1 409 Conflict\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
    });
    let formats = Formats::new().unwrap();
    let query = format(formats.contents, TYMED_ISTREAM.0 as u32, 0);
    let data: IDataObject = VirtualFiles {
        state: state.clone(),
        formats,
    }
    .into();
    assert_eq!(
        unsafe { data.GetData(&query) }.err().unwrap().code(),
        STG_E_READFAULT
    );
    assert_eq!(state.source_error().as_deref(), Some("source changed"));
    server.join().unwrap();
}

#[test]
fn shell_drop_preserves_directory_structure_and_file_bytes() {
    let _apartment = OleApartment::initialize().unwrap();
    let output = tempfile::tempdir().unwrap();
    let output_path: Vec<_> = output.path().as_os_str().encode_wide().chain([0]).collect();
    let shell_item: IShellItem =
        unsafe { SHCreateItemFromParsingName(PCWSTR(output_path.as_ptr()), None) }.unwrap();
    let target: IDropTarget = unsafe { shell_item.BindToHandler(None, &BHID_SFUIObject) }.unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let state =
        Arc::new(DragState::new(Arc::new(fixture_source(&listener, "folder", true))).unwrap());
    let payload = [0u8, 1, 2, 255];
    let sidecar = thread::spawn(move || {
        listener.set_nonblocking(true).unwrap();
        let deadline = Instant::now() + Duration::from_secs(5);
        let mut saw_empty = false;
        let mut saw_nested = false;
        while !saw_empty || !saw_nested {
            let mut socket = match listener.accept() {
                Ok((socket, _)) => socket,
                Err(error)
                    if error.kind() == std::io::ErrorKind::WouldBlock
                        && Instant::now() < deadline =>
                {
                    thread::sleep(Duration::from_millis(10));
                    continue;
                }
                Err(error) => {
                    panic!("missing Shell read: empty={saw_empty}, nested={saw_nested}: {error}")
                }
            };
            socket.set_nonblocking(false).unwrap();
            let headers = read_request(&socket);
            let line = headers.lines().next().unwrap();
            assert!(line.starts_with("GET /api/projects/fixture/fs/download-item?"));
            assert!(line.contains("version=fixture-version"));
            if line.contains("path=folder%2Fempty.bin") {
                saw_empty = true;
                socket
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                    .unwrap();
            } else {
                assert!(line.contains("path=folder%2Fnested%2Ffile.bin"));
                saw_nested = true;
                socket
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\n")
                    .unwrap();
                socket.write_all(&payload[..2]).unwrap();
                thread::sleep(Duration::from_millis(150));
                socket.write_all(&payload[2..]).unwrap();
            }
        }
    });
    let formats = Formats::new().unwrap();
    let contents = format(formats.contents, TYMED_ISTREAM.0 as u32, 0);
    let data: IDataObject = VirtualFiles {
        state: state.clone(),
        formats,
    }
    .into();
    let early_content = unsafe { data.GetData(&contents) }.err().unwrap();
    assert_eq!(early_content.code(), OLE_E_NOTRUNNING);
    assert!(state.plan.get().is_none());
    let cancelled = Arc::new(DragState::new(state.source.clone()).unwrap());
    let cancelled_source: IDropSource = DropSource(cancelled.clone()).into();
    let formats = Formats::new().unwrap();
    let descriptors = format(formats.descriptors, TYMED_HGLOBAL.0 as u32, -1);
    let cancelled_data: IDataObject = VirtualFiles {
        state: cancelled.clone(),
        formats,
    }
    .into();
    assert_eq!(
        unsafe { cancelled_source.QueryContinueDrag(true, MK_LBUTTON) },
        DRAGDROP_S_CANCEL
    );
    assert_eq!(
        unsafe { cancelled_data.GetData(&contents) }
            .err()
            .unwrap()
            .code(),
        OLE_E_NOTRUNNING
    );
    assert_eq!(
        unsafe { cancelled_data.GetData(&descriptors) }
            .err()
            .unwrap()
            .code(),
        OLE_E_NOTRUNNING
    );
    assert!(cancelled.plan.get().is_none());
    state
        .plan
        .set(Ok(DownloadPlan {
            name: "资料".into(),
            skipped: 0,
            entries: [
                ("", true, 0),
                ("empty", true, 0),
                ("nested", true, 0),
                ("nested/file.bin", false, 4),
                ("empty.bin", false, 0),
            ]
            .into_iter()
            .map(|(path, is_dir, size)| DownloadEntry {
                path: path.into(),
                is_dir,
                size,
                version: if is_dir {
                    String::new()
                } else {
                    "fixture-version".into()
                },
            })
            .collect(),
        }))
        .ok()
        .unwrap();
    let mut effect = DROPEFFECT_COPY;
    let point = POINTL::default();
    unsafe { target.DragEnter(&data, MK_LBUTTON, point, &mut effect) }.unwrap();
    assert_eq!(effect, DROPEFFECT_COPY);
    let drop_source: IDropSource = DropSource(state.clone()).into();
    assert_eq!(
        unsafe { drop_source.QueryContinueDrag(false, MODIFIERKEYS_FLAGS(0)) },
        DRAGDROP_S_DROP
    );
    unsafe { target.Drop(&data, MODIFIERKEYS_FLAGS(0), point, &mut effect) }.unwrap();
    assert_eq!(effect, DROPEFFECT_COPY);
    let deadline = Instant::now() + Duration::from_secs(5);
    let mut message = MSG::default();
    while state.in_operation.load(Ordering::Acquire) {
        assert!(
            Instant::now() < deadline,
            "Windows Shell did not finish the copy"
        );
        unsafe {
            while PeekMessageW(&mut message, None, 0, 0, PM_REMOVE).as_bool() {
                let _ = TranslateMessage(&message);
                DispatchMessageW(&message);
            }
        }
        thread::sleep(Duration::from_millis(10));
    }
    assert!(output.path().join("资料/empty").is_dir());
    assert_eq!(
        std::fs::metadata(output.path().join("资料/empty.bin"))
            .unwrap()
            .len(),
        0
    );
    assert_eq!(
        std::fs::read(output.path().join("资料/nested/file.bin")).unwrap(),
        payload
    );
    sidecar.join().unwrap();
}
