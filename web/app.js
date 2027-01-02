(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);
  const connDot = $('connDot');
  const connLabel = $('connLabel');
  const rttLabel = $('rttLabel');
  const micBtn = $('micBtn');
  const micBtnLabel = $('micBtnLabel');
  const micBtnSub = $('micBtnSub');
  const modeToggleBtn = $('modeToggleBtn');
  const modePttBtn = $('modePttBtn');
  const vuBar = $('vuBar');
  const wakeLabel = $('wakeLabel');
  const dictateInput = $('dictateInput');
  const sendCopyBtn = $('sendCopyBtn');
  const speechBtn = $('speechBtn');
  const pasteOption = $('pasteOption');
  const autoPasteChk = $('autoPasteChk');
  const autoPasteShiftChk = $('autoPasteShiftChk');
  const historyList = $('historyList');
  const clearHistoryBtn = $('clearHistoryBtn');
  const toastEl = $('toast');

  let ws = null;
  let pingTimer = null;
  let reconnectTimer = null;
  let stopReconnect = false;
  let allowPaste = false;
  let pttMode = false;
  let micActive = false;
  let audioCtx = null;
  let mediaStream = null;
  let workletNode = null;
  let wakeLock = null;
  let toastTimer = null;
  let recognition = null;
  const history = [];

  function toast(msg) {
    toastEl.textContent = msg;
    toastEl.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => toastEl.classList.remove('show'), 2400);
  }

  function setConn(state, text) {
    connDot.className = 'dot' + (state === 'ok' ? ' ok' : state === 'err' ? ' err' : '');
    connLabel.textContent = text;
  }

  function updateMicUI() {
    micBtn.classList.toggle('live', micActive);
    micBtn.setAttribute('aria-pressed', String(micActive));
    if (micActive) {
      micBtnLabel.textContent = pttMode ? 'Release to Mute' : 'Live — Tap to Mute';
      micBtnSub.textContent = 'Streaming';
    } else {
      micBtnLabel.textContent = pttMode ? 'Hold to Talk' : 'Tap to Talk';
      micBtnSub.textContent = 'Muted';
      vuBar.style.width = '0%';
    }
  }

  async function requestWakeLock() {
    if (!('wakeLock' in navigator) || wakeLock) return;
    try {
      wakeLock = await navigator.wakeLock.request('screen');
      wakeLabel.textContent = 'Wake lock: active';
      wakeLock.addEventListener('release', () => {
        wakeLock = null;
        wakeLabel.textContent = 'Wake lock: off';
      });
    } catch (_) {
      wakeLabel.textContent = 'Wake lock: unavailable';
    }
  }

  async function releaseWakeLock() {
    if (!wakeLock) return;
    try { await wakeLock.release(); } catch (_) {}
    wakeLock = null;
    wakeLabel.textContent = 'Wake lock: off';
  }

  function sendJSON(obj) {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(obj));
    }
  }

  async function ensureAudioPipeline() {
    if (audioCtx && workletNode) {
      if (audioCtx.state === 'suspended') await audioCtx.resume();
      return;
    }
    mediaStream = await navigator.mediaDevices.getUserMedia({
      audio: {
        echoCancellation: true,
        noiseSuppression: true,
        autoGainControl: true,
        channelCount: 1,
      },
      video: false,
    });
    audioCtx = new (window.AudioContext || window.webkitAudioContext)();
    await audioCtx.audioWorklet.addModule('/pcm-worklet.js');
    const source = audioCtx.createMediaStreamSource(mediaStream);
    workletNode = new AudioWorkletNode(audioCtx, 'pcm-resampler');
    const zeroGain = audioCtx.createGain();
    zeroGain.gain.value = 0;

    workletNode.port.onmessage = (e) => {
      if (!micActive) return;
      const { pcm, rms } = e.data;
      const pct = Math.min(100, Math.round(Math.sqrt(rms) * 140));
      vuBar.style.width = pct + '%';
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(pcm);
      }
    };

    source.connect(workletNode);
    workletNode.connect(zeroGain);
    zeroGain.connect(audioCtx.destination);
  }

  function teardownAudio() {
    if (workletNode) {
      workletNode.disconnect();
      workletNode.port.onmessage = null;
      workletNode = null;
    }
    if (mediaStream) {
      mediaStream.getTracks().forEach((t) => t.stop());
      mediaStream = null;
    }
    if (audioCtx) {
      audioCtx.close().catch(() => {});
      audioCtx = null;
    }
  }

  async function startMic() {
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      toast('Not connected');
      return;
    }
    try {
      await ensureAudioPipeline();
      micActive = true;
      updateMicUI();
      sendJSON({ type: 'mic_start' });
      await requestWakeLock();
    } catch (err) {
      toast('Mic error: ' + err.message);
      micActive = false;
      updateMicUI();
    }
  }

  function stopMic() {
    if (!micActive) return;
    micActive = false;
    updateMicUI();
    sendJSON({ type: 'mic_stop' });
    releaseWakeLock();
  }

  function connect() {
    if (stopReconnect) return;
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const url = `${proto}//${location.host}/ws`;
    setConn('wait', 'Connecting');

    ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';

    ws.onopen = () => {
      setConn('ok', 'Connected');
      clearInterval(pingTimer);
      sendJSON({ type: 'ping', ts: Date.now() });
      pingTimer = setInterval(() => sendJSON({ type: 'ping', ts: Date.now() }), 3000);
    };

    ws.onmessage = (ev) => {
      if (typeof ev.data !== 'string') return;
      let msg;
      try { msg = JSON.parse(ev.data); } catch (_) { return; }

      if (msg.type === 'pong' && typeof msg.ts === 'number') {
        const rtt = Math.max(0, Date.now() - msg.ts);
        rttLabel.textContent = `${rtt} ms`;
      } else if (msg.type === 'status') {
        allowPaste = Boolean(msg.allow_paste);
        pasteOption.hidden = !allowPaste;
        if (!allowPaste) {
          autoPasteChk.checked = false;
          autoPasteShiftChk.checked = false;
        }
        if (msg.mic_active === false && micActive) {
          micActive = false;
          updateMicUI();
          releaseWakeLock();
        }
        if (msg.reason === 'idle_timeout') {
          toast('Muted after idle timeout');
        }
      } else if (msg.type === 'dictate_ack') {
        if (msg.ok) {
          toast(msg.message || 'Copied to clipboard');
          if (msg.text_preview) addHistory(msg.text_preview);
        } else {
          toast('Dictate failed: ' + (msg.error || 'unknown error'));
        }
      }
    };

    ws.onclose = (ev) => {
      clearInterval(pingTimer);
      micActive = false;
      updateMicUI();
      releaseWakeLock();
      teardownAudio();
      rttLabel.textContent = '-- ms';

      if (ev.code === 1008 || ev.code === 4001 || ev.code === 4009) {
        stopReconnect = true;
        setConn('err', 'Locked / Auth');
        return;
      }
      setConn('err', 'Offline');
      if (!stopReconnect) {
        clearTimeout(reconnectTimer);
        reconnectTimer = setTimeout(connect, 2000);
      }
    };

    ws.onerror = () => {
      setConn('err', 'Error');
    };
  }

  function addHistory(text) {
    history.unshift(text);
    if (history.length > 15) history.pop();
    renderHistory();
  }

  function renderHistory() {
    historyList.textContent = '';
    for (const item of history) {
      const li = document.createElement('li');
      li.textContent = item;
      historyList.appendChild(li);
    }
  }

  // Tabs
  document.querySelectorAll('.tab').forEach((tab) => {
    tab.addEventListener('click', () => {
      const name = tab.dataset.tab;
      document.querySelectorAll('.tab').forEach((t) => {
        const active = t === tab;
        t.classList.toggle('active', active);
        t.setAttribute('aria-selected', String(active));
      });
      document.querySelectorAll('.panel').forEach((p) => {
        p.classList.toggle('active', p.id === `tab-${name}`);
      });
      if (name === 'dictate' && !micActive) {
        teardownAudio();
      }
    });
  });

  // Mic mode switch
  modeToggleBtn.addEventListener('click', () => {
    pttMode = false;
    modeToggleBtn.classList.add('active');
    modePttBtn.classList.remove('active');
    stopMic();
    updateMicUI();
  });

  modePttBtn.addEventListener('click', () => {
    pttMode = true;
    modePttBtn.classList.add('active');
    modeToggleBtn.classList.remove('active');
    stopMic();
    updateMicUI();
  });

  // Mic button (Toggle & PTT)
  micBtn.addEventListener('click', () => {
    if (pttMode) return;
    if (micActive) stopMic();
    else startMic();
  });

  micBtn.addEventListener('pointerdown', (e) => {
    if (!pttMode) return;
    e.preventDefault();
    micBtn.setPointerCapture(e.pointerId);
    startMic();
  });

  const endPtt = () => {
    if (pttMode && micActive) stopMic();
  };
  micBtn.addEventListener('pointerup', endPtt);
  micBtn.addEventListener('pointercancel', endPtt);

  // Mutually exclusive auto-paste checkboxes
  autoPasteChk.addEventListener('change', () => {
    if (autoPasteChk.checked) autoPasteShiftChk.checked = false;
  });
  autoPasteShiftChk.addEventListener('change', () => {
    if (autoPasteShiftChk.checked) autoPasteChk.checked = false;
  });

  // Quick Dictate
  sendCopyBtn.addEventListener('click', () => {
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      toast('Not connected');
      return;
    }
    const text = dictateInput.value.trim();
    if (!text) {
      toast('Enter or dictate text first');
      return;
    }
    let mode = 'copy';
    if (allowPaste && autoPasteShiftChk.checked) mode = 'paste_shift';
    else if (allowPaste && autoPasteChk.checked) mode = 'paste';
    sendJSON({ type: 'dictate', text, mode });
    addHistory(text);
    dictateInput.value = '';
  });

  clearHistoryBtn.addEventListener('click', () => {
    history.length = 0;
    renderHistory();
  });

  // Optional Web Speech API helper
  const SpeechRecognition = window.SpeechRecognition || window.webkitSpeechRecognition;
  if (SpeechRecognition) {
    speechBtn.hidden = false;
    let listening = false;
    recognition = new SpeechRecognition();
    recognition.lang = navigator.language || 'id-ID';
    recognition.continuous = false;
    recognition.interimResults = false;
    const resetVoiceBtn = () => {
      listening = false;
      speechBtn.classList.remove('listening');
      speechBtn.textContent = 'Voice';
    };
    recognition.onresult = (e) => {
      const t = Array.from(e.results).map((r) => r[0].transcript).join(' ').trim();
      if (t) dictateInput.value = (dictateInput.value + ' ' + t).trim();
    };
    recognition.onerror = (e) => {
      resetVoiceBtn();
      if (e.error === 'not-allowed' || e.error === 'service-not-allowed') {
        toast('Browser blocked Voice — use Gboard mic');
        dictateInput.focus();
      } else if (e.error === 'no-speech') {
        toast('No speech heard — try again or use Gboard mic');
      } else if (e.error === 'network') {
        toast('Speech service unavailable — use Gboard mic');
        dictateInput.focus();
      } else {
        toast(`Voice failed (${e.error}) — use Gboard mic`);
        dictateInput.focus();
      }
    };
    recognition.onend = () => {
      resetVoiceBtn();
    };
    speechBtn.addEventListener('click', () => {
      if (listening) {
        recognition.stop();
        return;
      }
      if (micActive) stopMic();
      teardownAudio();
      listening = true;
      speechBtn.classList.add('listening');
      speechBtn.textContent = 'Listening...';
      try {
        recognition.start();
      } catch (_) {
        resetVoiceBtn();
        toast('Voice unavailable — use Gboard mic');
        dictateInput.focus();
      }
    });
  }

  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && micActive) requestWakeLock();
  });

  updateMicUI();
  connect();
})();
