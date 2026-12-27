class MileviaMicrophone extends AudioWorkletProcessor {
  buffer = new Int16Array(1600);
  offset = 0;

  constructor() {
    super();
    this.port.onmessage = (event) => {
      if (event.data === "finish") {
        if (this.offset) {
          const final = this.buffer.slice(0, this.offset);
          this.port.postMessage(final, [final.buffer]);
          this.offset = 0;
        }
        this.port.postMessage("done");
      }
    };
  }

  process(inputs) {
    const channel = inputs[0]?.[0];
    if (!channel) return true;
    for (const sample of channel) {
      const bounded = Math.min(1, Math.max(-1, sample));
      this.buffer[this.offset++] = bounded * (bounded < 0 ? 32768 : 32767);
      if (this.offset === this.buffer.length) {
        this.port.postMessage(this.buffer, [this.buffer.buffer]);
        this.buffer = new Int16Array(1600);
        this.offset = 0;
      }
    }
    return true;
  }
}

registerProcessor("milevia-microphone", MileviaMicrophone);
