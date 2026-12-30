export function bytes64(bytes: Uint8Array): string {
  const parts: string[] = [];
  for (let index = 0; index < bytes.length; index += 0x8000) {
    parts.push(String.fromCharCode(...bytes.subarray(index, index + 0x8000)));
  }
  return btoa(parts.join(""));
}

export function decode64(data: string): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(atob(data), (value) => value.charCodeAt(0));
}

export async function waitForIceGathering(peer: RTCPeerConnection, signal: AbortSignal) {
  const deadline = AbortSignal.any([signal, AbortSignal.timeout(5000)]);
  await new Promise<void>((resolve, reject) => {
    function cleanup() {
      peer.removeEventListener("icegatheringstatechange", ready);
      deadline.removeEventListener("abort", cancelled);
    }

    function ready() {
      if (peer.iceGatheringState !== "complete") return;
      cleanup();
      resolve();
    }

    function cancelled() {
      cleanup();
      reject(signal.aborted ? signal.reason : new Error("收集 OpenAI 实时连接候选地址超时"));
    }

    if (deadline.aborted) { cancelled(); return; }
    peer.addEventListener("icegatheringstatechange", ready);
    deadline.addEventListener("abort", cancelled, { once: true });
    ready();
  });
}

export function wave(chunks: Int16Array[]): string {
  const size = chunks.reduce((count, chunk) => count + chunk.byteLength, 0);
  const buffer = new ArrayBuffer(44 + size);
  const header = new DataView(buffer);
  const bytes = new Uint8Array(buffer);
  const write = (offset: number, value: string) => bytes.set(new TextEncoder().encode(value), offset);
  write(0, "RIFF");
  header.setUint32(4, 36 + size, true);
  write(8, "WAVEfmt ");
  header.setUint32(16, 16, true);
  header.setUint16(20, 1, true);
  header.setUint16(22, 1, true);
  header.setUint32(24, 16000, true);
  header.setUint32(28, 32000, true);
  header.setUint16(32, 2, true);
  header.setUint16(34, 16, true);
  write(36, "data");
  header.setUint32(40, size, true);
  let offset = 44;
  for (const chunk of chunks) {
    bytes.set(new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength), offset);
    offset += chunk.byteLength;
  }
  return bytes64(bytes);
}

let microphoneContext: AudioContext | undefined;
let workletReady: Promise<void> | undefined;

export async function prepareMicrophone() {
  if (!navigator.mediaDevices?.getUserMedia) throw new Error("此 Windows WebView 无法访问麦克风");
  const context = microphoneContext ??= new AudioContext({ sampleRate: 16000 });
  if (context.state !== "running") {
    let timeout: number | undefined;
    try {
      await Promise.race([
        context.resume(),
        new Promise<never>((_, reject) => {
          timeout = window.setTimeout(() => reject(new Error("首次使用，请在助手窗口按住麦克风按钮")), 1500);
        }),
      ]);
    } finally { window.clearTimeout(timeout); }
  }
  workletReady ??= context.audioWorklet.addModule(new URL("/desktop-assistant-microphone.js", location.href).href)
    .catch((error) => { workletReady = undefined; throw error; });
  await workletReady;
  return context;
}

export async function microphone(onAudio: (audio: Int16Array) => void) {
  const context = await prepareMicrophone();
  const stream = await navigator.mediaDevices.getUserMedia({
    audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true },
  });
  try {
    const source = context.createMediaStreamSource(stream);
    const processor = new AudioWorkletNode(context, "milevia-microphone");
    let flushed: (() => void) | undefined;
    let closed = false;
    processor.port.onmessage = (event: MessageEvent<Int16Array | "done">) => {
      if (event.data === "done") flushed?.();
      else if (!closed) onAudio(event.data);
    };
    source.connect(processor);
    processor.connect(context.destination);
    const close = () => {
      if (closed) return;
      closed = true;
      flushed?.();
      processor.port.close();
      processor.disconnect();
      source.disconnect();
      stream.getTracks().forEach((track) => track.stop());
    };
    return {
      close,
      async finish() {
        if (closed) return;
        await new Promise<void>((resolve) => {
          const timeout = window.setTimeout(() => flushed?.(), 120);
          flushed = () => { window.clearTimeout(timeout); resolve(); };
          processor.port.postMessage("finish");
        });
        close();
      },
    };
  } catch (error) {
    stream.getTracks().forEach((track) => track.stop());
    throw error;
  }
}

export function audioPlayer() {
  const context = new AudioContext({ sampleRate: 24000 });
  void context.resume();
  const sources = new Set<AudioBufferSourceNode>();
  let nextTime = 0;
  function interrupt() {
    for (const node of sources) node.stop();
    sources.clear();
    nextTime = 0;
  }
  return {
    play(base64: string) {
      const bytes = decode64(base64);
      if (bytes.byteLength % 2 !== 0) return;
      const input = new Int16Array(bytes.buffer);
      const buffer = context.createBuffer(1, input.length, 24000);
      const channel = buffer.getChannelData(0);
      input.forEach((value, index) => { channel[index] = value / 32768; });
      const node = context.createBufferSource();
      node.buffer = buffer;
      node.connect(context.destination);
      nextTime = Math.max(context.currentTime, nextTime);
      sources.add(node);
      node.onended = () => sources.delete(node);
      node.start(nextTime);
      nextTime += buffer.duration;
    },
    interrupt,
    close() { interrupt(); void context.close(); },
  };
}
