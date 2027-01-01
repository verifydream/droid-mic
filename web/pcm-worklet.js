const TARGET_RATE = 16000;
const CHUNK_SAMPLES = 320; // 20 ms at 16 kHz

class PCMResamplerProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this.ratio = sampleRate / TARGET_RATE;
    this.pos = 0;
    this.prev = 0;
    this.hasPrev = false;
    this.out = new Int16Array(CHUNK_SAMPLES);
    this.outIdx = 0;
    this.sumSq = 0;
  }

  process(inputs) {
    const input = inputs[0];
    if (!input || input.length === 0 || input[0].length === 0) {
      return true;
    }

    const src = input[0];
    const srcLen = src.length;

    while (this.pos < srcLen) {
      let sample;
      const idx = Math.floor(this.pos);
      const frac = this.pos - idx;

      if (idx < 0) {
        const a = this.hasPrev ? this.prev : src[0];
        sample = a + (src[0] - a) * (frac + 1);
      } else if (idx + 1 < srcLen) {
        sample = src[idx] + (src[idx + 1] - src[idx]) * frac;
      } else {
        sample = src[srcLen - 1];
      }

      if (sample > 1) sample = 1;
      else if (sample < -1) sample = -1;

      this.sumSq += sample * sample;
      this.out[this.outIdx++] = sample < 0 ? Math.round(sample * 32768) : Math.round(sample * 32767);

      if (this.outIdx === CHUNK_SAMPLES) {
        const rms = Math.sqrt(this.sumSq / CHUNK_SAMPLES);
        const buf = this.out.buffer;
        this.port.postMessage({ pcm: buf, rms }, [buf]);
        this.out = new Int16Array(CHUNK_SAMPLES);
        this.outIdx = 0;
        this.sumSq = 0;
      }

      this.pos += this.ratio;
    }

    this.prev = src[srcLen - 1];
    this.hasPrev = true;
    this.pos -= srcLen;
    return true;
  }
}

registerProcessor('pcm-resampler', PCMResamplerProcessor);
