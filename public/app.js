const ROOM_ID_STORAGE_PREFIX = 'stop_host_token:';
const RECONNECT_DELAYS_MS = [500, 1000, 2000, 5000];
const STALE_BANNER_DELAY_MS = 2000;
const CLIENT_PING_INTERVAL_MS = 15_000;
const CLIENT_PONG_TIMEOUT_MS = 8_000;
const FALLBACK_POLL_INTERVAL_MS = 4_000;

const views = {
  home: document.getElementById('view-home'),
  host: document.getElementById('view-host'),
  viewer: document.getElementById('view-viewer'),
  notFound: document.getElementById('view-not-found'),
};

const metaThemeColor = document.getElementById('meta-theme-color');
const joinForm = document.getElementById('join-form');
const roomInput = document.getElementById('room-input');
const btnJoin = document.getElementById('btn-join');
const joinError = document.getElementById('join-error');
const btnCreate = document.getElementById('btn-create');
const createError = document.getElementById('create-error');
const btnBackHome = document.getElementById('btn-back-home');

const hostRoomIdEl = document.getElementById('host-room-id');
const hostViewerCountEl = document.getElementById('host-viewer-count');
const hostConnBadgeEl = document.getElementById('host-conn-badge');
const hostReconnectBanner = document.getElementById('host-reconnect-banner');
const btnCopyId = document.getElementById('btn-copy-id');
const btnCopyLink = document.getElementById('btn-copy-link');
const btnStart = document.getElementById('btn-start');
const btnStop = document.getElementById('btn-stop');
const startActiveTag = document.getElementById('start-active-tag');
const stopActiveTag = document.getElementById('stop-active-tag');

const viewerRoomIdEl = document.getElementById('viewer-room-id');
const viewerConnBadgeEl = document.getElementById('viewer-conn-badge');
const viewerReconnectBanner = document.getElementById('viewer-reconnect-banner');
const viewerStatusTextEl = document.getElementById('viewer-status-text');

const state = {
  sessionId: 0,
  roomId: '',
  hostToken: null,
  status: 'STOP',
  seq: 0,
  viewerCount: 0,
  ws: null,
  reconnectAttempt: 0,
  reconnectTimer: null,
  staleBannerTimer: null,
  pingInterval: null,
  pongTimeout: null,
  fallbackPollTimer: null,
  localOpId: 0,
  ackedOpId: 0,
  opTimeout: null,
  wakeLock: null,
};

function normalizeRoomId(value) {
  return String(value || '')
    .trim()
    .toUpperCase();
}

function saveHostToken(roomId, token) {
  try {
    localStorage.setItem(`${ROOM_ID_STORAGE_PREFIX}${roomId}`, token);
    return true;
  } catch {
    return false;
  }
}

function loadHostToken(roomId) {
  try {
    return localStorage.getItem(`${ROOM_ID_STORAGE_PREFIX}${roomId}`);
  } catch {
    return null;
  }
}

function clearHostToken(roomId) {
  try {
    localStorage.removeItem(`${ROOM_ID_STORAGE_PREFIX}${roomId}`);
  } catch {
    // Ignore storage unavailability in restricted browsing contexts.
  }
}

function extractHostTokenFromHash() {
  const hash = window.location.hash || '';
  if (!hash.startsWith('#')) {
    return null;
  }
  const params = new URLSearchParams(hash.slice(1));
  const token = params.get('host');
  return token && token.length > 0 ? token : null;
}

function showView(name) {
  for (const [key, section] of Object.entries(views)) {
    section.hidden = key !== name;
  }
  if (name !== 'viewer') {
    metaThemeColor.setAttribute('content', '#111827');
  }
}

function setConnectionState(mode) {
  const badges = [hostConnBadgeEl, viewerConnBadgeEl];
  const labels = {
    live: 'Live',
    syncing: 'HTTP Sync',
    offline: 'Reconnecting',
    connecting: 'Connecting',
  };
  const label = labels[mode] || 'Connecting';

  for (const badge of badges) {
    badge.dataset.state = mode;
    badge.textContent = label;
  }

  if (mode === 'live' || mode === 'syncing') {
    clearTimeout(state.staleBannerTimer);
    state.staleBannerTimer = null;
    hostReconnectBanner.hidden = true;
    viewerReconnectBanner.hidden = true;
  } else if (mode === 'offline' && !state.staleBannerTimer) {
    state.staleBannerTimer = setTimeout(() => {
      if (state.roomId) {
        hostReconnectBanner.hidden = false;
        viewerReconnectBanner.hidden = false;
      }
    }, STALE_BANNER_DELAY_MS);
  }
}

function renderStatus() {
  const isReady = state.seq > 0 || state.localOpId > 0;
  const isStart = isReady && state.status === 'START';
  const isStop = isReady && state.status === 'STOP';

  // Host UI
  btnStart.classList.toggle('is-active', isStart);
  btnStop.classList.toggle('is-active', isStop);
  btnStart.setAttribute('aria-pressed', String(isStart));
  btnStop.setAttribute('aria-pressed', String(isStop));
  startActiveTag.hidden = !isStart;
  stopActiveTag.hidden = !isStop;

  // Viewer UI
  if (!isReady) {
    views.viewer.dataset.status = 'LOADING';
    viewerStatusTextEl.textContent = 'Connecting…';
    if (!views.viewer.hidden) {
      metaThemeColor.setAttribute('content', '#111827');
    }
    return;
  }

  views.viewer.dataset.status = state.status;
  viewerStatusTextEl.textContent = state.status;

  if (!views.viewer.hidden) {
    metaThemeColor.setAttribute('content', isStart ? '#16a34a' : '#dc2626');
  }
}

function renderViewerCount() {
  const count = state.viewerCount;
  hostViewerCountEl.textContent = `${count} watching`;
}

function applySnapshot(snapshot) {
  if (!snapshot || typeof snapshot !== 'object') {
    return;
  }

  if (typeof snapshot.viewerCount === 'number') {
    state.viewerCount = snapshot.viewerCount;
    renderViewerCount();
  }

  const hasPendingLocalOp = state.localOpId > state.ackedOpId;

  if (
    typeof snapshot.seq === 'number' &&
    snapshot.seq >= state.seq &&
    (snapshot.status === 'START' || snapshot.status === 'STOP')
  ) {
    state.seq = snapshot.seq;
    if (!hasPendingLocalOp) {
      state.status = snapshot.status;
      renderStatus();
    }
  }
}

async function acquireWakeLock() {
  if (!state.roomId || document.visibilityState !== 'visible') {
    return;
  }
  if (!('wakeLock' in navigator) || typeof navigator.wakeLock?.request !== 'function') {
    return;
  }
  if (state.wakeLock) {
    return;
  }
  try {
    const lock = await navigator.wakeLock.request('screen');
    state.wakeLock = lock;
    lock.addEventListener('release', () => {
      if (state.wakeLock === lock) {
        state.wakeLock = null;
      }
    });
  } catch {
    // Wake Lock requires HTTPS/supported browser; silently fall back.
  }
}

function releaseWakeLock() {
  if (state.wakeLock) {
    state.wakeLock.release().catch(() => {});
    state.wakeLock = null;
  }
}

function stopHeartbeat() {
  clearInterval(state.pingInterval);
  state.pingInterval = null;
  clearTimeout(state.pongTimeout);
  state.pongTimeout = null;
}

function resetPongTimeout() {
  clearTimeout(state.pongTimeout);
  state.pongTimeout = null;
}

function stopFallbackPolling() {
  clearInterval(state.fallbackPollTimer);
  state.fallbackPollTimer = null;
}

function cleanupRoomSession() {
  state.sessionId += 1;
  state.roomId = '';
  state.hostToken = null;
  state.seq = 0;
  state.status = 'STOP';
  state.viewerCount = 0;
  state.reconnectAttempt = 0;
  state.localOpId = 0;
  state.ackedOpId = 0;

  clearTimeout(state.reconnectTimer);
  state.reconnectTimer = null;
  clearTimeout(state.staleBannerTimer);
  state.staleBannerTimer = null;
  clearTimeout(state.opTimeout);
  state.opTimeout = null;
  stopHeartbeat();
  stopFallbackPolling();
  hostReconnectBanner.hidden = true;
  viewerReconnectBanner.hidden = true;

  if (state.ws) {
    const oldWs = state.ws;
    state.ws = null;
    oldWs.onopen = null;
    oldWs.onmessage = null;
    oldWs.onerror = null;
    oldWs.onclose = null;
    try {
      oldWs.close();
    } catch {
      // Ignore close errors.
    }
  }

  releaseWakeLock();
}

function renderActiveRoomView() {
  if (state.hostToken) {
    hostRoomIdEl.textContent = state.roomId;
    showView('host');
  } else {
    viewerRoomIdEl.textContent = state.roomId;
    showView('viewer');
  }
  renderStatus();
  renderViewerCount();
}

function handleRoomNotFound(sessionId) {
  if (sessionId !== state.sessionId) {
    return;
  }
  cleanupRoomSession();
  showView('notFound');
}

async function pollSnapshotOnce(sessionId) {
  if (sessionId !== state.sessionId || !state.roomId || document.visibilityState === 'hidden') {
    return;
  }

  try {
    const res = await fetchSnapshot(state.roomId);
    if (sessionId !== state.sessionId) {
      return;
    }
    if (res.notFound) {
      handleRoomNotFound(sessionId);
      return;
    }
    applySnapshot(res.snapshot);
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) {
      setConnectionState('syncing');
    }
  } catch {
    if (sessionId === state.sessionId && (!state.ws || state.ws.readyState !== WebSocket.OPEN)) {
      setConnectionState('offline');
    }
  }
}

function startFallbackPolling(sessionId) {
  if (state.fallbackPollTimer || sessionId !== state.sessionId || !state.roomId) {
    return;
  }
  if (state.seq === 0) {
    pollSnapshotOnce(sessionId);
  }
  state.fallbackPollTimer = setInterval(() => {
    if (sessionId !== state.sessionId || !state.roomId) {
      stopFallbackPolling();
      return;
    }
    if (state.ws && state.ws.readyState === WebSocket.OPEN) {
      stopFallbackPolling();
      return;
    }
    pollSnapshotOnce(sessionId);
  }, FALLBACK_POLL_INTERVAL_MS);
}

function probeHeartbeat(sessionId, ws) {
  if (sessionId !== state.sessionId || state.ws !== ws || ws.readyState !== WebSocket.OPEN) {
    stopHeartbeat();
    return;
  }
  if (document.visibilityState === 'hidden') {
    return;
  }

  try {
    ws.send(JSON.stringify({ type: 'ping' }));
  } catch {
    return;
  }

  if (!state.pongTimeout) {
    state.pongTimeout = setTimeout(() => {
      if (sessionId !== state.sessionId || state.ws !== ws) {
        return;
      }
      stopHeartbeat();
      state.ws = null;
      try {
        ws.close();
      } catch {
        // Ignore close errors on dead socket.
      }
      scheduleReconnect(sessionId);
      pollSnapshotOnce(sessionId);
    }, CLIENT_PONG_TIMEOUT_MS);
  }
}

function startHeartbeat(sessionId, ws) {
  stopHeartbeat();
  state.pingInterval = setInterval(() => {
    probeHeartbeat(sessionId, ws);
  }, CLIENT_PING_INTERVAL_MS);
}

function scheduleReconnect(sessionId) {
  if (sessionId !== state.sessionId || !state.roomId) {
    return;
  }
  clearTimeout(state.reconnectTimer);
  const delay =
    RECONNECT_DELAYS_MS[Math.min(state.reconnectAttempt, RECONNECT_DELAYS_MS.length - 1)];
  state.reconnectAttempt += 1;

  if (!state.fallbackPollTimer) {
    setConnectionState('offline');
  }
  startFallbackPolling(sessionId);

  state.reconnectTimer = setTimeout(() => {
    if (sessionId === state.sessionId && state.roomId) {
      connectWebSocket(sessionId);
    }
  }, delay);
}

function connectWebSocket(sessionId) {
  if (sessionId !== state.sessionId || !state.roomId) {
    return;
  }

  clearTimeout(state.reconnectTimer);
  state.reconnectTimer = null;

  if (state.ws && (state.ws.readyState === WebSocket.OPEN || state.ws.readyState === WebSocket.CONNECTING)) {
    return;
  }

  const wsProtocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  const wsUrl = `${wsProtocol}//${window.location.host}/ws?room=${encodeURIComponent(state.roomId)}`;
  const ws = new WebSocket(wsUrl);
  state.ws = ws;

  ws.addEventListener('open', () => {
    if (sessionId !== state.sessionId || state.ws !== ws) {
      ws.close();
      return;
    }
    state.reconnectAttempt = 0;
    stopFallbackPolling();
    setConnectionState('live');
    startHeartbeat(sessionId, ws);
    if (state.hostToken) {
      ws.send(JSON.stringify({ type: 'host_auth', hostToken: state.hostToken }));
    }
  });

  ws.addEventListener('message', (event) => {
    if (sessionId !== state.sessionId || state.ws !== ws) {
      return;
    }
    resetPongTimeout();

    let msg;
    try {
      msg = JSON.parse(event.data);
    } catch {
      return;
    }

    if (msg.type === 'state' || msg.type === 'pong') {
      applySnapshot(msg);
    } else if (msg.type === 'ack') {
      if (typeof msg.opId === 'number' && msg.opId > state.ackedOpId) {
        state.ackedOpId = msg.opId;
      }
      if (state.ackedOpId >= state.localOpId) {
        clearTimeout(state.opTimeout);
        state.opTimeout = null;
      }
      applySnapshot(msg);
    } else if (msg.type === 'viewers' && typeof msg.viewerCount === 'number') {
      state.viewerCount = msg.viewerCount;
      renderViewerCount();
    } else if (msg.type === 'host_auth_result' && msg.ok === false) {
      state.localOpId = 0;
      state.ackedOpId = 0;
      clearTimeout(state.opTimeout);
      state.opTimeout = null;
      clearHostToken(state.roomId);
      state.hostToken = null;
      renderActiveRoomView();
    } else if (msg.type === 'error') {
      if (msg.code === 'ROOM_NOT_FOUND') {
        handleRoomNotFound(sessionId);
      } else if (msg.code === 'UNAUTHORIZED' || msg.code === 'FORBIDDEN') {
        state.localOpId = 0;
        state.ackedOpId = 0;
        clearTimeout(state.opTimeout);
        state.opTimeout = null;
        clearHostToken(state.roomId);
        state.hostToken = null;
        renderActiveRoomView();
        resyncActiveRoom();
      }
    }
  });

  ws.addEventListener('close', (event) => {
    if (state.ws !== ws) {
      return;
    }
    state.ws = null;
    stopHeartbeat();
    if (sessionId !== state.sessionId) {
      return;
    }
    if (event.code === 4004) {
      handleRoomNotFound(sessionId);
      return;
    }
    scheduleReconnect(sessionId);
  });

  ws.addEventListener('error', () => {
    // Close event handles reconnect scheduling.
  });
}

async function fetchWithTimeout(url, options = {}, timeoutMs = 5000) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    return await fetch(url, { ...options, signal: controller.signal });
  } finally {
    clearTimeout(timer);
  }
}

async function fetchSnapshot(roomId) {
  const response = await fetchWithTimeout(`/api/rooms/${encodeURIComponent(roomId)}`, {
    cache: 'no-store',
  });
  if (response.status === 404) {
    return { notFound: true };
  }
  if (!response.ok) {
    throw new Error(`HTTP ${response.status}`);
  }
  return { snapshot: await response.json() };
}

async function enterRoom(rawRoomId, initialData = null) {
  const roomId = normalizeRoomId(rawRoomId);
  cleanupRoomSession();
  const sessionId = state.sessionId;

  const hashToken = extractHostTokenFromHash();
  let hostToken = hashToken || loadHostToken(roomId);
  if (hashToken) {
    const saved = saveHostToken(roomId, hashToken);
    if (saved) {
      window.history.replaceState(null, '', `/r/${encodeURIComponent(roomId)}`);
    }
  }

  state.roomId = roomId;
  state.hostToken = hostToken;
  setConnectionState('connecting');

  if (initialData) {
    applySnapshot(initialData);
  }
  renderActiveRoomView();
  connectWebSocket(sessionId);
  acquireWakeLock();
}

async function resyncActiveRoom() {
  const sessionId = state.sessionId;
  const roomId = state.roomId;
  if (!roomId) {
    return;
  }

  await pollSnapshotOnce(sessionId);

  if (sessionId === state.sessionId && state.roomId) {
    if (state.ws && state.ws.readyState === WebSocket.OPEN) {
      probeHeartbeat(sessionId, state.ws);
    } else {
      connectWebSocket(sessionId);
    }
  }
}

async function sendHostStatus(nextStatus) {
  if (!state.roomId || !state.hostToken) {
    return;
  }

  const sessionId = state.sessionId;
  const roomId = state.roomId;

  // Immediate optimistic feedback on the host screen (0ms tap response).
  state.localOpId += 1;
  const opId = state.localOpId;
  state.status = nextStatus;
  renderStatus();
  navigator.vibrate?.(15);

  clearTimeout(state.opTimeout);
  state.opTimeout = setTimeout(() => {
    if (sessionId === state.sessionId && state.localOpId > state.ackedOpId) {
      state.ackedOpId = state.localOpId;
      resyncActiveRoom();
    }
  }, 2500);

  // Fast path: send directly over the hot WebSocket pipe without HTTP overhead.
  if (state.ws && state.ws.readyState === WebSocket.OPEN) {
    try {
      state.ws.send(
        JSON.stringify({
          type: 'set_status',
          hostToken: state.hostToken,
          status: nextStatus,
          opId,
        }),
      );
      return;
    } catch {
      // Fall through to HTTP POST if send fails.
    }
  }

  // Fallback path when WebSocket is disconnected or blocked.
  try {
    const response = await fetchWithTimeout(`/api/rooms/${encodeURIComponent(roomId)}/state`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${state.hostToken}`,
      },
      body: JSON.stringify({ status: nextStatus }),
    });

    if (sessionId !== state.sessionId) {
      return;
    }

    if (response.status === 401 || response.status === 403) {
      state.localOpId = 0;
      state.ackedOpId = 0;
      clearTimeout(state.opTimeout);
      state.opTimeout = null;
      clearHostToken(roomId);
      state.hostToken = null;
      renderActiveRoomView();
      resyncActiveRoom();
      return;
    }

    if (response.status === 404) {
      handleRoomNotFound(sessionId);
      return;
    }

    if (response.ok) {
      const updated = await response.json();
      if (opId > state.ackedOpId) {
        state.ackedOpId = opId;
      }
      if (state.ackedOpId >= state.localOpId) {
        clearTimeout(state.opTimeout);
        state.opTimeout = null;
      }
      applySnapshot(updated);
    }
  } catch {
    if (sessionId === state.sessionId) {
      state.ackedOpId = state.localOpId;
      clearTimeout(state.opTimeout);
      state.opTimeout = null;
      resyncActiveRoom();
    }
  }
}

async function copyText(text, buttonEl, defaultLabel) {
  let copied = false;
  if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
    try {
      await navigator.clipboard.writeText(text);
      copied = true;
    } catch {
      copied = false;
    }
  }

  if (!copied) {
    const textarea = document.createElement('textarea');
    textarea.value = text;
    textarea.setAttribute('readonly', '');
    textarea.style.position = 'fixed';
    textarea.style.opacity = '0';
    document.body.appendChild(textarea);
    textarea.select();
    try {
      copied = document.execCommand('copy');
    } catch {
      copied = false;
    }
    document.body.removeChild(textarea);
  }

  buttonEl.textContent = copied ? 'Copied!' : 'Copy failed';
  setTimeout(() => {
    buttonEl.textContent = defaultLabel;
  }, 1500);
}

function showHome() {
  cleanupRoomSession();
  joinError.hidden = true;
  createError.hidden = true;
  showView('home');
}

function syncRoute() {
  const pathMatch = /^\/r\/([^/]+)\/?$/i.exec(window.location.pathname);
  if (pathMatch) {
    const roomId = decodeURIComponent(pathMatch[1]);
    enterRoom(roomId);
    return;
  }
  showHome();
}

roomInput.addEventListener('input', () => {
  const cleaned = roomInput.value
    .toUpperCase()
    .replace(/[^A-Z0-9]/g, '')
    .slice(0, 6);
  if (roomInput.value !== cleaned) {
    roomInput.value = cleaned;
  }
  joinError.hidden = true;
});

joinForm.addEventListener('submit', async (event) => {
  event.preventDefault();
  const roomId = normalizeRoomId(roomInput.value);
  joinError.hidden = true;

  if (!roomId) {
    joinError.textContent = 'Please enter a Room ID.';
    joinError.hidden = false;
    roomInput.focus();
    return;
  }

  btnJoin.disabled = true;
  try {
    const res = await fetchSnapshot(roomId);
    if (res.notFound) {
      joinError.textContent = 'Room not found. Check the Room ID.';
      joinError.hidden = false;
      return;
    }
    window.history.pushState(null, '', `/r/${encodeURIComponent(res.snapshot.roomId)}`);
    await enterRoom(res.snapshot.roomId, res.snapshot);
  } catch {
    joinError.textContent = 'Unable to connect. Try again.';
    joinError.hidden = false;
  } finally {
    btnJoin.disabled = false;
  }
});

btnCreate.addEventListener('click', async () => {
  createError.hidden = true;
  btnCreate.disabled = true;

  try {
    const response = await fetchWithTimeout('/api/rooms', { method: 'POST' });
    if (response.status === 429) {
      createError.textContent = 'Too many rooms created. Please wait a minute.';
      createError.hidden = false;
      return;
    }
    if (!response.ok) {
      throw new Error(`HTTP ${response.status}`);
    }

    const created = await response.json();
    const saved = saveHostToken(created.roomId, created.hostToken);
    const targetUrl = saved
      ? `/r/${encodeURIComponent(created.roomId)}`
      : `/r/${encodeURIComponent(created.roomId)}#host=${encodeURIComponent(created.hostToken)}`;

    window.history.pushState(null, '', targetUrl);
    await enterRoom(created.roomId, { ...created, viewerCount: 0 });
  } catch {
    createError.textContent = 'Failed to create room. Try again.';
    createError.hidden = false;
  } finally {
    btnCreate.disabled = false;
  }
});

btnStart.addEventListener('click', () => sendHostStatus('START'));
btnStop.addEventListener('click', () => sendHostStatus('STOP'));

btnCopyId.addEventListener('click', () => {
  if (state.roomId) {
    copyText(state.roomId, btnCopyId, 'Copy ID');
  }
});

btnCopyLink.addEventListener('click', () => {
  if (state.roomId) {
    const shareUrl = `${window.location.origin}/r/${encodeURIComponent(state.roomId)}`;
    copyText(shareUrl, btnCopyLink, 'Copy Link');
  }
});

btnBackHome.addEventListener('click', () => {
  window.history.pushState(null, '', '/');
  showHome();
});

window.addEventListener('popstate', syncRoute);

document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible' && state.roomId) {
    resyncActiveRoom();
    acquireWakeLock();
  }
});

window.addEventListener('pageshow', () => {
  if (state.roomId) {
    resyncActiveRoom();
  }
});

window.addEventListener('online', () => {
  if (state.roomId) {
    resyncActiveRoom();
  }
});

syncRoute();
