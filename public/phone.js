import { captureContinuous } from './continuous-audio.js';

const $ = id => document.getElementById(id);

const MODULES = [
  { id: 'browser', label: '브라우저', desc: '마이크 녹음·자막 UI·제어' },
  { id: 'phone_module', label: '전화 모듈', desc: 'STT/TTS·8 kHz 변환·제어' },
  { id: 'stt', label: 'STT (Whisper)', desc: '16 kHz WAV → 텍스트+시각' },
  { id: 'translator', label: '번역 모듈', desc: '텍스트 R/W 판단·1회 확정' },
  { id: 'tts', label: 'TTS (Kyoko)', desc: '확정 일본어 → 8 kHz PCMU' },
  { id: 'phone_line', label: '전화 회선', desc: 'LocalPhone 20 ms·mark/clear' },
  { id: 'mock_shop', label: '모의 매장', desc: 'Twilio 대체 가상 점원' },
  { id: 'local_llm', label: '로컬 LLM', desc: '상황별 점원 일본어 생성' },
];
const MODULE_LABEL = Object.fromEntries(MODULES.map(m => [m.id, m.label]));
const DEBUG_PREF_KEY = 'yoyaku.phone.debug_enabled';
const SUMMARY_STATUS_LABELS = {
  unconfirmed: '미확정',
  requested: '요청 중',
  waitlist: '대기 · 가예약',
  confirmed_by_shop: '가게 확정 언급',
  cancelled: '취소 · 불가',
};
const SUMMARY_FIELDS = [
  ['date', '날짜', true],
  ['time', '시간', true],
  ['party_size', '인원', true],
  ['seating', '좌석', true],
  ['name', '성함', true],
  ['phone', '연락처', false],
  ['allergies', '알레르기 · 요청', false],
  ['cancellation_policy', '취소 규정', false],
  ['notes', '메모', false],
];

let call = null;
let lastCallId = null;
let events = null;
let micCapture = null;
let statsTimer = null;
let services = {};
let config = { real_phone_ready: false };
let modelState = {};
let models = [];
let managedModels = false;
let modelSwitching = false;
let stopSeq = 0;
let busy = false;
let userTranslating = false;
let activeOutboundSeqs = new Set();
let bargeInInFlight = false;

let turnMap = new Map();
let debugLogs = [];
let debugSeenSeq = new Set();
let moduleCounts = Object.fromEntries(MODULES.map(m => [m.id, { in: 0, out: 0 }]));
let moduleTimers = {};

let historySessions = [];
let selectedHistoryId = null;
let audioCtx = null;

function activeCallId() {
  return call?.id || lastCallId;
}

function isTestMode() {
  // 실제 전화 회선(Twilio/SIP) 연동 전에는 항상 테스트 모드 ON으로 고정한다.
  if (!config.real_phone_ready) return true;
  return $('toggle-test-mode').checked;
}

function isDebugEnabled() {
  return $('toggle-debug-mode').checked;
}

function showError(msg = '') {
  $('phone-error').textContent = msg;
  $('phone-error').hidden = !msg;
}

function setStatus(text, tone = '') {
  const el = $('phone-status');
  el.textContent = text;
  el.className = `status-pill${tone ? ' ' + tone : ''}`;
}

function formatDuration(ms) {
  if (!ms || ms < 0) return '0.00초';
  return `${(ms / 1000).toFixed(2)}초`;
}

function formatBytes(n) {
  if (!n) return '0 B';
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(2)} MB`;
}

function formatTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('ko-KR', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit' });
}

function audioURL(callId, filename, download = false) {
  return `/api/phone/history/${encodeURIComponent(callId)}/audio/${encodeURIComponent(filename)}${download ? '?download=1' : ''}`;
}

function logURL(callId, download = false) {
  return `/api/phone/history/${encodeURIComponent(callId)}/log${download ? '?download=1' : ''}`;
}

function switchTab(name) {
  for (const tab of ['main', 'history']) {
    const selected = tab === name;
    $(`tab-btn-${tab}`).setAttribute('aria-selected', String(selected));
    $(`panel-${tab}`).hidden = !selected;
  }
  if (name === 'history') loadHistoryList(true);
}

function applyModeUI() {
  const realReady = Boolean(config.real_phone_ready);
  const testToggle = $('toggle-test-mode');
  if (!realReady) {
    testToggle.checked = true;
    testToggle.disabled = true;
    testToggle.setAttribute('aria-disabled', 'true');
  } else {
    testToggle.disabled = Boolean(call);
    testToggle.setAttribute('aria-disabled', String(Boolean(call)));
  }

  const testOn = isTestMode();
  const debugOn = isDebugEnabled();

  $('test-mode-wrap').classList.toggle('locked', !realReady);
  $('test-mode-wrap').classList.toggle('active', testOn);
  $('test-mode-lock-pill').textContent = realReady
    ? (testOn ? 'ON · 모의 테스트' : 'OFF · 실제 전화')
    : 'ON 고정 · 실제 전화 미연동';

  $('debug-mode-wrap').classList.toggle('active', debugOn);
  $('test-mode-panel').hidden = !testOn;
  $('real-phone-panel').hidden = testOn;
  $('manual-tools-box').hidden = !testOn;
  $('phone-start').textContent = testOn ? '모의 매장 전화 시작' : '실제 가게 전화 걸기';

  $('phone-shell').classList.toggle('debug-open', debugOn);
  $('main-workspace').classList.toggle('debug-open', debugOn);
  $('main-debug-col').hidden = !debugOn;
  $('phone-telemetry').hidden = !debugOn;
  $('phone-log-path').hidden = !debugOn || !$('phone-log-path').textContent;

  if (debugOn) renderDebugLogs();
  refreshControls();
}

function initPipelineBoard() {
  const board = $('pipeline-board');
  board.replaceChildren(...MODULES.map(m => {
    const card = document.createElement('div');
    card.className = 'module-node';
    card.id = `mod-node-${m.id}`;
    const head = document.createElement('div');
    head.className = 'module-node-head';
    const title = document.createElement('span');
    title.className = 'module-node-title';
    title.textContent = m.label;
    const count = document.createElement('span');
    count.className = 'module-node-count';
    count.id = `mod-count-${m.id}`;
    count.textContent = '송 0 · 수 0';
    head.append(title, count);
    const desc = document.createElement('p');
    desc.className = 'module-node-desc';
    desc.textContent = m.desc;
    card.append(head, desc);
    return card;
  }));
}

function resetModuleCounters() {
  moduleCounts = Object.fromEntries(MODULES.map(m => [m.id, { in: 0, out: 0 }]));
  for (const m of MODULES) {
    const el = $(`mod-count-${m.id}`);
    if (el) el.textContent = '송 0 · 수 0';
    $(`mod-node-${m.id}`)?.classList.remove('active');
  }
}

function pulseModule(id, dir) {
  if (!moduleCounts[id]) return;
  moduleCounts[id][dir]++;
  const countEl = $(`mod-count-${id}`);
  if (countEl) countEl.textContent = `송 ${moduleCounts[id].out} · 수 ${moduleCounts[id].in}`;
  const node = $(`mod-node-${id}`);
  if (node) {
    node.classList.add('active');
    clearTimeout(moduleTimers[id]);
    moduleTimers[id] = setTimeout(() => node.classList.remove('active'), 900);
  }
}

function refreshControls() {
  const active = Boolean(call);
  const testOn = isTestMode();
  const canStart = !active && !busy && !modelSwitching && Boolean(services.live) && (testOn || Boolean(config.real_phone_ready));
  $('phone-start').disabled = !canStart;
  $('phone-end').disabled = !active || busy;
  $('phone-stop-output').disabled = !active;
  $('mock-shop-enabled').disabled = active || !config.mock_shop_ready;
  $('shop-scenario').disabled = active || !$('mock-shop-enabled').checked;
  $('shop-situation').disabled = active || !$('mock-shop-enabled').checked;
  $('phone-mic').disabled = active;
  $('use-mic').disabled = active;
  $('auto-greeting').disabled = active;
  $('phone-check').disabled = active || modelSwitching;
  $('phone-model').disabled = active || busy || modelSwitching || !managedModels;
  const chosenModel = models.find(m => m.id === $('phone-model').value);
  $('phone-switch-model').disabled = active || busy || modelSwitching || !managedModels
    || !chosenModel || !chosenModel.installed || Boolean(chosenModel.translation_only)
    || chosenModel.id === modelState.active;
  $('inject-phone-wav').disabled = !active;
  $('inject-user-wav').disabled = !active;
  for (const btn of $('shop-sample-buttons').querySelectorAll('button')) btn.disabled = !active;
}

async function listMics() {
  if (!navigator.mediaDevices?.enumerateDevices) return;
  const inputs = (await navigator.mediaDevices.enumerateDevices()).filter(d => d.kind === 'audioinput');
  const prev = $('phone-mic').value;
  $('phone-mic').replaceChildren(...[{ deviceId: '', label: '기본 마이크' }, ...inputs.filter(d => d.deviceId !== 'default')].map((d, i) => {
    const opt = document.createElement('option');
    opt.value = d.deviceId;
    opt.textContent = d.label || `입력 장치 ${i}`;
    return opt;
  }));
  if ([...$('phone-mic').options].some(o => o.value === prev)) $('phone-mic').value = prev;
}

async function loadModels() {
  try {
    const res = await fetch('/api/models');
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || '모델 목록 조회 실패');
    modelState = data;
    models = Array.isArray(data.models) ? data.models : [];
    managedModels = true;
    const chosen = data.active ?? data.target ?? models.find(m => m.id === $('phone-model').value && m.installed && !m.translation_only)?.id ?? data.default;
    $('phone-model').replaceChildren(...models.map(m => {
      const opt = document.createElement('option');
      opt.value = m.id;
      opt.textContent = `${m.name}${m.default ? ' · 기본' : ''}${m.translation_only ? ' · 번역 전용(전화 불가)' : ''}${m.installed ? '' : ' · 미설치'}`;
      // 번역 전용 모델이 이미 실행 중이면 현재 상태를 표시하되, 다른 번역 전용·미설치 모델로의 전환은 막는다.
      opt.disabled = (!m.installed || Boolean(m.translation_only)) && m.id !== data.active;
      return opt;
    }));
    if (chosen) $('phone-model').value = chosen;
    const activeName = models.find(m => m.id === data.active)?.name ?? data.active;
    $('phone-model-status').textContent = data.state === 'ready'
      ? `활성: ${activeName} · 미설치 모델은 ./yoyaku models setup ID로 추가`
      : (data.state === 'loading' || data.state === 'stopping')
        ? '모델을 전환하고 있어요…'
        : (data.error ?? '모델을 선택해 적용하세요.');
  } catch {
    managedModels = false;
    $('phone-model-status').textContent = '모델 전환을 쓰려면 ./yoyaku serve를 실행해 주세요.';
  }
  refreshControls();
}

async function switchModel() {
  const profile = $('phone-model').value;
  if (call || busy || modelSwitching || !managedModels || !profile || profile === modelState.active) return;
  modelSwitching = true;
  showError('');
  $('phone-model-status').textContent = '기존 모델을 내리고 선택한 모델을 불러오고 있어요…';
  refreshControls();
  try {
    const res = await fetch('/api/models/switch', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profile }),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || '모델 전환에 실패했습니다.');
    await checkHealth();
    setStatus(`모델 전환 완료 (${modelState.active || profile})`);
  } catch (err) {
    showError(err.message);
    await loadModels();
  } finally {
    modelSwitching = false;
    refreshControls();
  }
}

async function checkHealth() {
  try {
    const res = await fetch('/api/health');
    services = await res.json();
    $('phone-health').textContent = `모델 ${services.model ?? '꺼짐'} · STT ${services.languages?.includes('ja') ? '한/일 연결됨' : '확인 필요'}${config.mock_shop_ready ? ' · 모의 매장 준비됨' : ''}`;
    if (!services.live) showError('전화 통역과 모의 매장 테스트에는 범용 LLM과 한국어·일본어 음성 인식이 필요합니다. ./yoyaku serve를 실행해 주세요.');
    else showError('');
  } catch {
    showError('로컬 통역 서버에 연결할 수 없습니다.');
  }
  await loadModels();
  refreshControls();
}

function syncScenarioDescription() {
  const scenarios = config.shop_scenarios || [];
  const chosen = scenarios.find(s => s.id === $('shop-scenario').value);
  if (chosen) $('shop-situation').value = chosen.situation;
}

async function loadConfig() {
  try {
    const res = await fetch('/api/phone/config');
    if (!res.ok) return;
    config = await res.json();
    if (Array.isArray(config.shop_scenarios)) {
      $('shop-scenario').replaceChildren(...config.shop_scenarios.map(s => {
        const opt = document.createElement('option');
        opt.value = s.id;
        opt.textContent = s.title;
        return opt;
      }));
      syncScenarioDescription();
    }
    if (Array.isArray(config.shop_samples)) {
      $('shop-sample-buttons').replaceChildren(...config.shop_samples.map(sample => {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'secondary';
        btn.disabled = true;
        btn.textContent = `점원 음성: ${sample.label}`;
        btn.title = `${sample.ja}\n(${sample.ko})`;
        btn.addEventListener('click', () => triggerShopSay(sample.ja));
        return btn;
      }));
    }
    applyModeUI();
  } catch {}
}

function buildTurnElement(turn, callId) {
  const isShop = turn.track === 'shop';
  const article = document.createElement('article');
  article.className = `turn-card ${turn.track}`;

  const header = document.createElement('div');
  header.className = 'turn-header';
  const speaker = document.createElement('span');
  speaker.className = 'turn-speaker';
  speaker.textContent = isShop
    ? `A · 상대방 (매장 · 8 kHz 전화 음성) · #${turn.segment_id}`
    : `B · 나 (한국어 마이크 → 매장 일본어 송출) · #${turn.segment_id}`;
  const state = document.createElement('span');
  state.className = `turn-state ${turn.stateTone || (turn.provisional ? 'pending' : 'done')}`;
  state.textContent = turn.status || (turn.provisional ? '인식·번역 중' : '완료');
  header.append(speaker, state);

  const grid = document.createElement('div');
  grid.className = 'turn-bilingual';

  const origBox = document.createElement('div');
  origBox.className = 'lang-box';
  const origTag = document.createElement('span');
  origTag.className = 'lang-tag';
  origTag.textContent = isShop ? '상대방 원어 (JA)' : '내 원어 (KO)';
  const origText = document.createElement('p');
  origText.className = `lang-text${turn.original ? '' : ' pending'}`;
  origText.lang = isShop ? 'ja' : 'ko';
  origText.textContent = turn.original || '음성 인식 대기 중…';
  origBox.append(origTag, origText);

  const trBox = document.createElement('div');
  trBox.className = 'lang-box translated-box';
  const trTag = document.createElement('span');
  trTag.className = 'lang-tag';
  trTag.textContent = isShop ? '번역 (KO 자막)' : '번역 (JA 매장 송출)';
  const trText = document.createElement('p');
  trText.className = `lang-text${(!turn.translated || turn.provisional) ? ' pending' : ''}`;
  trText.lang = isShop ? 'ko' : 'ja';
  trText.textContent = turn.translated || (isShop ? '한국어 번역 대기 중…' : '문장 완결(R) 후 일본어 번역 대기…');
  trBox.append(trTag, trText);

  grid.append(origBox, trBox);
  article.append(header, grid);

  if (Array.isArray(turn.warnings) && turn.warnings.length > 0) {
    const warnList = document.createElement('div');
    warnList.className = 'turn-warnings';
    for (const w of turn.warnings) {
      if (!w?.message) continue;
      const item = document.createElement('div');
      item.className = 'turn-warning-item';
      item.textContent = `⚠ ${w.message}`;
      warnList.append(item);
    }
    if (warnList.childElementCount > 0) article.append(warnList);
  }

  if (callId && Array.isArray(turn.audio_files) && turn.audio_files.length > 0) {
    const audioRow = document.createElement('div');
    audioRow.className = 'turn-audio-row';
    for (const file of turn.audio_files) {
      const chip = document.createElement('div');
      chip.className = 'mini-audio-chip';
      const label = document.createElement('span');
      label.textContent = file.includes('user_mic') ? '내 마이크 WAV'
        : file.includes('user_phone_out') ? '매장 송출 8 kHz WAV'
        : '매장 수신 8 kHz WAV';
      const audio = document.createElement('audio');
      audio.controls = true;
      audio.preload = 'none';
      audio.src = audioURL(callId, file);
      chip.append(label, audio);
      audioRow.append(chip);
    }
    article.append(audioRow);
  }
  return article;
}

function getOrCreateTurn(track, segId) {
  const key = `${track}:${segId}`;
  if (!turnMap.has(key)) {
    turnMap.set(key, {
      key,
      track,
      segment_id: segId,
      original: '',
      translated: '',
      provisional: true,
      status: '인식 대기',
      stateTone: 'pending',
      warnings: [],
      audio_files: [],
      el: null,
    });
  }
  return turnMap.get(key);
}

function renderTurn(turn) {
  const container = $('phone-conversation');
  container.querySelector('.empty')?.remove();
  const nextEl = buildTurnElement(turn, activeCallId());
  if (turn.el && turn.el.parentNode === container) {
    container.replaceChild(nextEl, turn.el);
  } else {
    container.append(nextEl);
  }
  turn.el = nextEl;
  $('badge-turns').textContent = String(turnMap.size);
  container.scrollTop = container.scrollHeight;
}

function buildSummaryGridItems(summary) {
  const nodes = [];
  for (const [key, label, alwaysShow] of SUMMARY_FIELDS) {
    const val = (summary?.[key] || '').trim();
    if (!val && !alwaysShow) continue;
    const box = document.createElement('div');
    box.className = 'summary-field';
    const dt = document.createElement('dt');
    dt.textContent = label;
    const dd = document.createElement('dd');
    dd.textContent = val || '—';
    if (!val) dd.className = 'empty-val';
    box.append(dt, dd);
    nodes.push(box);
  }
  return nodes;
}

function renderLiveSummary(summary) {
  const card = $('reservation-summary-card');
  if (!summary) {
    card.hidden = true;
    $('summary-grid').replaceChildren();
    return;
  }
  const status = SUMMARY_STATUS_LABELS[summary.status] ? summary.status : 'unconfirmed';
  const badge = $('summary-status-badge');
  badge.className = `summary-badge status-${status}`;
  badge.textContent = SUMMARY_STATUS_LABELS[status];
  $('summary-grid').replaceChildren(...buildSummaryGridItems(summary));
  card.hidden = false;
}

function attachAudioToTurn(turn, filename) {
  if (!filename) return;
  if (!turn.audio_files.includes(filename)) {
    turn.audio_files.push(filename);
  }
}

function buildCommEntryElement(entry, callId) {
  const card = document.createElement('div');
  card.className = 'comm-entry';

  const head = document.createElement('div');
  head.className = 'comm-entry-head';

  const seq = document.createElement('span');
  seq.className = 'comm-seq';
  seq.textContent = `#${entry.seq}`;

  const elapsed = document.createElement('span');
  elapsed.className = 'comm-time';
  elapsed.textContent = `+${entry.elapsed_ms ?? 0}ms`;

  const from = document.createElement('span');
  from.className = `mod-badge mod-${entry.from}`;
  from.textContent = MODULE_LABEL[entry.from] || entry.from;

  const arrow = document.createElement('span');
  arrow.className = 'comm-arrow';
  arrow.textContent = '→';

  const to = document.createElement('span');
  to.className = `mod-badge mod-${entry.to}`;
  to.textContent = MODULE_LABEL[entry.to] || entry.to;

  const kind = document.createElement('span');
  kind.className = 'comm-kind';
  kind.textContent = entry.kind;

  head.append(seq, elapsed, from, arrow, to, kind);

  if (entry.latency_ms !== undefined && entry.latency_ms !== null) {
    const lat = document.createElement('span');
    lat.className = 'comm-latency';
    lat.textContent = `${entry.latency_ms} ms`;
    head.append(lat);
  }

  if (entry.track) {
    const trk = document.createElement('span');
    trk.className = 'comm-track';
    trk.textContent = entry.track === 'user' ? '내 발화' : entry.track === 'shop' ? '매장' : '시스템';
    head.append(trk);
  }

  const summary = document.createElement('p');
  summary.className = 'comm-summary';
  summary.textContent = entry.summary || entry.kind;

  card.append(head, summary);

  if (entry.audio_file && callId) {
    const row = document.createElement('div');
    row.className = 'turn-audio-row';
    const chip = document.createElement('div');
    chip.className = 'mini-audio-chip';
    const lbl = document.createElement('span');
    lbl.textContent = entry.audio_file;
    const audio = document.createElement('audio');
    audio.controls = true;
    audio.preload = 'none';
    audio.src = audioURL(callId, entry.audio_file);
    const dl = document.createElement('a');
    dl.className = 'text';
    dl.href = audioURL(callId, entry.audio_file, true);
    dl.textContent = 'WAV 저장';
    chip.append(lbl, audio, dl);
    row.append(chip);
    card.append(row);
  }

  if (entry.payload && Object.keys(entry.payload).length > 0) {
    const details = document.createElement('details');
    details.className = 'comm-payload';
    const sum = document.createElement('summary');
    sum.textContent = '전달 데이터(JSON) 펼치기';
    const pre = document.createElement('pre');
    pre.textContent = JSON.stringify(entry.payload, null, 2);
    details.append(sum, pre);
    card.append(details);
  }

  return card;
}

function matchesDebugFilter(entry) {
  const mod = $('debug-filter-module').value;
  const track = $('debug-filter-track').value;
  const query = $('debug-filter-query').value.trim().toLowerCase();
  const hideAck = $('debug-hide-ack').checked;
  if (hideAck && entry.kind === 'translator.audio.processed') return false;
  if (mod && entry.from !== mod && entry.to !== mod) return false;
  if (track && entry.track !== track) return false;
  if (query) {
    const hay = `${entry.kind} ${entry.from} ${entry.to} ${entry.summary || ''} ${entry.window_id || ''} ${entry.segment_id || ''} ${JSON.stringify(entry.payload || {})}`.toLowerCase();
    if (!hay.includes(query)) return false;
  }
  return true;
}

function renderDebugLogs() {
  const list = $('debug-log-list');
  const filtered = debugLogs.filter(matchesDebugFilter);
  if (filtered.length === 0) {
    list.replaceChildren();
    const p = document.createElement('p');
    p.className = 'empty';
    p.textContent = debugLogs.length === 0
      ? '통화를 시작하면 모듈 간 모든 전달 과정이 파일 로그(.jsonl)로 기록되며 여기에 표시됩니다.'
      : '현재 필터 조건과 일치하는 모듈 통신 로그가 없습니다.';
    list.append(p);
    return;
  }
  const frag = document.createDocumentFragment();
  for (const entry of filtered) {
    frag.append(buildCommEntryElement(entry, activeCallId()));
  }
  list.replaceChildren(frag);
  if ($('debug-autoscroll').checked) list.scrollTop = list.scrollHeight;
}

function appendDebugLog(entry, livePulse = true) {
  if (!entry || debugSeenSeq.has(entry.seq)) return;
  debugSeenSeq.add(entry.seq);
  debugLogs.push(entry);
  if (debugLogs.length > 2000) debugLogs.shift();
  $('badge-logs').textContent = String(debugLogs.length);
  if (livePulse) {
    pulseModule(entry.from, 'out');
    pulseModule(entry.to, 'in');
  } else {
    if (moduleCounts[entry.from]) moduleCounts[entry.from].out++;
    if (moduleCounts[entry.to]) moduleCounts[entry.to].in++;
    for (const id of [entry.from, entry.to]) {
      const el = $(`mod-count-${id}`);
      if (el && moduleCounts[id]) el.textContent = `송 ${moduleCounts[id].out} · 수 ${moduleCounts[id].in}`;
    }
  }
  if (isDebugEnabled() && matchesDebugFilter(entry)) {
    const list = $('debug-log-list');
    list.querySelector('.empty')?.remove();
    list.append(buildCommEntryElement(entry, activeCallId()));
    if ($('debug-autoscroll').checked) list.scrollTop = list.scrollHeight;
  }
}

async function drawWaveform(canvas, url, audioEl) {
  const ctx = canvas.getContext('2d');
  const dpr = window.devicePixelRatio || 1;
  const width = Math.max(canvas.clientWidth || 520, 260);
  const height = 56;
  canvas.width = width * dpr;
  canvas.height = height * dpr;
  ctx.scale(dpr, dpr);

  const renderPlaceholder = msg => {
    ctx.clearRect(0, 0, width, height);
    ctx.fillStyle = '#f8faf6';
    ctx.fillRect(0, 0, width, height);
    ctx.fillStyle = '#7c8b7b';
    ctx.font = '11px -apple-system, sans-serif';
    ctx.fillText(msg, 12, 32);
  };
  renderPlaceholder('WAV 파형 불러오는 중…');

  try {
    const res = await fetch(url);
    if (!res.ok) throw new Error('WAV 로드 실패');
    const buf = await res.arrayBuffer();
    if (!audioCtx) audioCtx = new (window.AudioContext || window.webkitAudioContext)();
    const decoded = await audioCtx.decodeAudioData(buf.slice(0));
    const data = decoded.getChannelData(0);

    const bars = Math.min(Math.floor(width / 2), 320);
    const step = Math.max(1, Math.floor(data.length / bars));
    const peaks = new Float32Array(bars);
    let maxPeak = 0.01;
    for (let i = 0; i < bars; i++) {
      let max = 0;
      const start = i * step;
      const end = Math.min(start + step, data.length);
      for (let j = start; j < end; j++) {
        const v = Math.abs(data[j]);
        if (v > max) max = v;
      }
      peaks[i] = max;
      if (max > maxPeak) maxPeak = max;
    }

    const draw = progress => {
      ctx.clearRect(0, 0, width, height);
      ctx.fillStyle = '#fbfcf9';
      ctx.fillRect(0, 0, width, height);
      ctx.strokeStyle = '#e5ece2';
      ctx.beginPath();
      ctx.moveTo(0, height / 2);
      ctx.lineTo(width, height / 2);
      ctx.stroke();

      const barW = width / bars;
      const playedX = progress * width;
      for (let i = 0; i < bars; i++) {
        const amp = Math.max(2, (peaks[i] / maxPeak) * (height * 0.44));
        const x = i * barW;
        ctx.fillStyle = x <= playedX ? '#235643' : '#9ab9a4';
        ctx.fillRect(x, height / 2 - amp, Math.max(1.2, barW - 0.8), amp * 2);
      }
      if (progress > 0 && progress < 1) {
        ctx.strokeStyle = '#ad4e3e';
        ctx.lineWidth = 1.5;
        ctx.beginPath();
        ctx.moveTo(playedX, 0);
        ctx.lineTo(playedX, height);
        ctx.stroke();
        ctx.lineWidth = 1;
      }
    };

    draw(0);
    audioEl.addEventListener('timeupdate', () => {
      const p = audioEl.duration ? audioEl.currentTime / audioEl.duration : 0;
      draw(p);
    });
    audioEl.addEventListener('ended', () => draw(0));
    canvas.addEventListener('click', ev => {
      if (!audioEl.duration) return;
      const rect = canvas.getBoundingClientRect();
      const ratio = Math.min(1, Math.max(0, (ev.clientX - rect.left) / rect.width));
      audioEl.currentTime = ratio * audioEl.duration;
      draw(ratio);
    });
  } catch {
    renderPlaceholder('파형을 표시할 수 없습니다 (아래 플레이어로 재생 가능)');
  }
}

function buildWavCard(callId, clip) {
  const isFull = clip.kind.startsWith('session_');
  const card = document.createElement('div');
  card.className = `wav-card${isFull ? ' full-track' : ''}`;

  const head = document.createElement('div');
  head.className = 'wav-card-head';
  const title = document.createElement('span');
  title.className = 'wav-title';
  title.textContent = clip.label || clip.filename;
  const meta = document.createElement('span');
  meta.className = 'wav-meta';
  meta.textContent = `${clip.filename} · ${clip.sample_rate || 16000}Hz · ${formatDuration(clip.duration_ms)} · ${formatBytes(clip.bytes)}`;
  head.append(title, meta);
  card.append(head);

  if (clip.text) {
    const txt = document.createElement('p');
    txt.className = 'wav-text';
    txt.textContent = `발화: ${clip.text}`;
    card.append(txt);
  }

  const canvas = document.createElement('canvas');
  canvas.className = 'wav-canvas';
  canvas.title = '파형을 클릭해 원하는 지점으로 이동할 수 있습니다';

  const controls = document.createElement('div');
  controls.className = 'wav-controls';
  const audio = document.createElement('audio');
  audio.controls = true;
  audio.preload = 'metadata';
  const url = audioURL(callId, clip.filename);
  audio.src = url;

  const dl = document.createElement('a');
  dl.className = 'secondary btn-sm';
  dl.href = audioURL(callId, clip.filename, true);
  dl.textContent = 'WAV 다운로드';

  controls.append(audio, dl);
  card.append(canvas, controls);
  requestAnimationFrame(() => drawWaveform(canvas, url, audio));
  return card;
}

function renderHistoryDetail(detail) {
  const box = $('history-detail');
  if (!detail || !detail.meta) {
    box.replaceChildren();
    const empty = document.createElement('div');
    empty.className = 'empty';
    empty.style.padding = '48px 20px';
    empty.textContent = '세션 정보를 불러오지 못했습니다.';
    box.append(empty);
    return;
  }
  const { meta, logs = [] } = detail;
  const frag = document.createDocumentFragment();

  const head = document.createElement('div');
  head.className = 'history-detail-head';
  const left = document.createElement('div');
  const h2 = document.createElement('h2');
  h2.textContent = meta.id;
  const sub = document.createElement('div');
  sub.style.cssText = 'font-size:12px;color:#627564;margin-top:4px';
  sub.textContent = `${formatTime(meta.started_at)} · 모델 ${meta.model || '—'} · 프리셋 ${meta.shop_scenario || '—'} · 상태 ${meta.status} · 수신 ${meta.stats?.inbound_frames ?? 0}F / 송신 ${meta.stats?.outbound_frames ?? 0}F · mark ${meta.stats?.marks_completed ?? 0}/${meta.stats?.marks_sent ?? 0}`;
  left.append(h2, sub);

  const actions = document.createElement('div');
  actions.style.cssText = 'display:flex;gap:8px;align-items:center;flex-wrap:wrap';
  if (meta.log_path) {
    const pathSpan = document.createElement('span');
    pathSpan.className = 'log-path-pill';
    pathSpan.textContent = meta.log_path;
    actions.append(pathSpan);
  }
  const dlLog = document.createElement('a');
  dlLog.className = 'secondary btn-sm';
  dlLog.href = logURL(meta.id, true);
  dlLog.textContent = 'module-comm.jsonl 받기';
  actions.append(dlLog);
  head.append(left, actions);
  frag.append(head);

  // 1) 녹음된 WAV 오디오 & 파형
  const wavSec = document.createElement('section');
  wavSec.className = 'history-section';
  const wavH3 = document.createElement('h3');
  wavH3.textContent = `녹음된 WAV 오디오 파일 (${(meta.audio_files || []).length}개)`;
  wavSec.append(wavH3);

  const files = meta.audio_files || [];
  if (files.length === 0) {
    const p = document.createElement('p');
    p.style.cssText = 'font-size:12px;color:#748373;margin:0';
    p.textContent = '저장된 WAV 파일이 없습니다. 통화 중 발화가 확정되거나 통화를 종료하면 전체 트랙 녹음과 발화별 WAV 파일이 저장됩니다.';
    wavSec.append(p);
  } else {
    const fullFiles = files.filter(f => f.kind.startsWith('session_'));
    const clipFiles = files.filter(f => !f.kind.startsWith('session_'));
    const grid = document.createElement('div');
    grid.className = 'wav-grid';
    for (const clip of [...fullFiles, ...clipFiles]) {
      grid.append(buildWavCard(meta.id, clip));
    }
    wavSec.append(grid);
  }
  frag.append(wavSec);

  // 2) 예약 정보 메모 (최종 요약이 있으면 표시)
  if (meta.reservation_summary) {
    const sumSec = document.createElement('section');
    sumSec.className = 'history-section';
    const status = SUMMARY_STATUS_LABELS[meta.reservation_summary.status] ? meta.reservation_summary.status : 'unconfirmed';
    const sumH3 = document.createElement('h3');
    const sumTitle = document.createElement('span');
    sumTitle.textContent = '예약 정보 메모 (참고용 요약)';
    const sumBadge = document.createElement('span');
    sumBadge.className = `summary-badge status-${status}`;
    sumBadge.textContent = SUMMARY_STATUS_LABELS[status];
    sumH3.append(sumTitle, sumBadge);
    const dl = document.createElement('dl');
    dl.className = 'summary-grid';
    dl.append(...buildSummaryGridItems(meta.reservation_summary));
    sumSec.append(sumH3, dl);
    frag.append(sumSec);
  }

  // 3) 대화 기록 (원어 + 번역)
  const turnSec = document.createElement('section');
  turnSec.className = 'history-section';
  const turnH3 = document.createElement('h3');
  turnH3.textContent = `대화 기록 · 원어 + 번역 (${(meta.turns || []).length}턴)`;
  turnSec.append(turnH3);

  const turns = meta.turns || [];
  if (turns.length === 0) {
    const p = document.createElement('p');
    p.style.cssText = 'font-size:12px;color:#748373;margin:0';
    p.textContent = '기록된 대화가 없습니다.';
    turnSec.append(p);
  } else {
    const conv = document.createElement('div');
    conv.style.cssText = 'display:flex;flex-direction:column;gap:12px';
    for (const t of turns) {
      conv.append(buildTurnElement(t, meta.id));
    }
    turnSec.append(conv);
  }
  frag.append(turnSec);

  // 3) 저장된 모듈 통신 파일 로그
  const logSec = document.createElement('section');
  logSec.className = 'history-section';
  const logH3 = document.createElement('h3');
  const logTitle = document.createElement('span');
  logTitle.textContent = `저장된 모듈 통신 파일 로그 (${logs.length}건)`;
  const modSel = document.createElement('select');
  modSel.style.cssText = 'width:auto;padding:5px 8px;font-size:12px';
  for (const [val, lbl] of [['', '전체 모듈'], ...MODULES.map(m => [m.id, m.label])]) {
    const opt = document.createElement('option');
    opt.value = val;
    opt.textContent = lbl;
    modSel.append(opt);
  }
  logH3.append(logTitle, modSel);
  logSec.append(logH3);

  const logList = document.createElement('div');
  logList.className = 'comm-log-list';
  logList.style.maxHeight = '420px';

  const drawHistoryLogs = () => {
    const filterMod = modSel.value;
    const filtered = logs.filter(e => !filterMod || e.from === filterMod || e.to === filterMod);
    if (filtered.length === 0) {
      logList.replaceChildren();
      const p = document.createElement('p');
      p.className = 'empty';
      p.textContent = '표시할 통신 로그가 없습니다.';
      logList.append(p);
      return;
    }
    const f = document.createDocumentFragment();
    for (const entry of filtered) {
      f.append(buildCommEntryElement(entry, meta.id));
    }
    logList.replaceChildren(f);
  };
  modSel.addEventListener('change', drawHistoryLogs);
  drawHistoryLogs();
  logSec.append(logList);
  frag.append(logSec);

  box.replaceChildren(frag);
}

async function selectHistorySession(callId) {
  selectedHistoryId = callId;
  renderHistorySidebar();
  try {
    const res = await fetch(`/api/phone/history/${encodeURIComponent(callId)}`);
    if (!res.ok) throw new Error('불러오기 실패');
    const detail = await res.json();
    renderHistoryDetail(detail);
  } catch {
    renderHistoryDetail(null);
  }
}

function renderHistorySidebar() {
  const list = $('history-list');
  const q = $('history-search').value.trim().toLowerCase();
  $('badge-history').textContent = String(historySessions.length);
  const filtered = historySessions.filter(s => {
    if (!q) return true;
    return `${s.id} ${s.shop_scenario || ''} ${s.model || ''} ${s.status || ''}`.toLowerCase().includes(q);
  });
  if (filtered.length === 0) {
    list.replaceChildren();
    const p = document.createElement('p');
    p.className = 'empty';
    p.style.cssText = 'padding:18px 8px;font-size:12px';
    p.textContent = historySessions.length === 0
      ? '저장된 통화 이력이 아직 없습니다. 통화를 시작하면 자동으로 파일 로그와 녹음 WAV가 저장됩니다.'
      : '검색 조건과 일치하는 통화 이력이 없습니다.';
    list.append(p);
    return;
  }
  list.replaceChildren(...filtered.map(s => {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = `history-item${s.id === selectedHistoryId ? ' selected' : ''}`;
    const top = document.createElement('div');
    top.className = 'history-item-top';
    const id = document.createElement('span');
    id.className = 'history-item-id';
    id.textContent = s.id;
    const badge = document.createElement('span');
    badge.className = `turn-state ${s.status === 'in-progress' ? 'pending' : 'done'}`;
    badge.textContent = s.status === 'in-progress' ? '진행 중' : '종료됨';
    top.append(id, badge);

    const meta = document.createElement('div');
    meta.className = 'history-item-meta';
    const modeTag = s.mock_shop_enabled ? `테스트(${s.shop_scenario || 'mock'})` : '수동/실제';
    meta.textContent = `${formatTime(s.started_at)} · ${modeTag} · 대화 ${s.turn_count ?? 0} · 로그 ${s.log_count ?? 0} · WAV ${s.audio_count ?? 0}`;
    btn.append(top, meta);
    btn.addEventListener('click', () => selectHistorySession(s.id));
    return btn;
  }));
}

async function loadHistoryList(autoSelect = false) {
  try {
    const res = await fetch('/api/phone/history');
    if (!res.ok) return;
    const data = await res.json();
    historySessions = Array.isArray(data.sessions) ? data.sessions : [];
    renderHistorySidebar();
    if (autoSelect && historySessions.length > 0 && (!selectedHistoryId || !historySessions.some(s => s.id === selectedHistoryId))) {
      await selectHistorySession(historySessions[0].id);
    }
  } catch {}
}

function renderStats(info) {
  if (!info) return;
  const s = info.stats || {};
  const shopLabel = info.mock_shop_enabled ? `모의 매장(${info.shop_scenario})` : '수동 주입';
  const bargeTag = s.barge_ins ? ` · 끼어들기 ${s.barge_ins}` : '';
  $('phone-telemetry').textContent = `상대: ${shopLabel} · 수신 ${s.inbound_frames ?? 0}F · 송신 ${s.outbound_frames ?? 0}F · mark ${s.marks_completed ?? 0}/${s.marks_sent ?? 0} · clear ${s.clears_sent ?? 0}${bargeTag}`;
  if (info.log_path) {
    $('phone-log-path').textContent = info.log_path;
    $('phone-log-path').hidden = !isDebugEnabled();
    $('debug-file-info').textContent = info.log_path;
  }
  if (info.id) {
    const dl = $('debug-download-log');
    dl.href = logURL(info.id, true);
    dl.hidden = false;
  }
}

async function pollStats() {
  if (!call) return;
  try {
    const res = await fetch(`/api/phone/calls/${call.id}`);
    if (!res.ok) return;
    const info = await res.json();
    renderStats(info);
    if (info.closed) await cleanup('통화가 종료되었습니다.');
  } catch {}
}

function handleEvent(ev) {
  if (ev.type === 'ready' && ev.call) {
    renderStats(ev.call);
    return;
  }
  if (ev.type === 'debug.sync') {
    if (Array.isArray(ev.logs)) {
      for (const entry of ev.logs) appendDebugLog(entry, false);
    }
    if (turnMap.size === 0 && Array.isArray(ev.meta?.turns)) {
      for (const saved of ev.meta.turns) {
        const t = getOrCreateTurn(saved.track, saved.segment_id);
        t.original = saved.original || '';
        t.translated = saved.translated || '';
        t.provisional = Boolean(saved.provisional);
        t.status = saved.status || '';
        t.stateTone = t.provisional ? 'pending' : 'done';
        t.warnings = Array.isArray(saved.warnings) ? saved.warnings : [];
        if (Array.isArray(saved.audio_files)) {
          for (const f of saved.audio_files) attachAudioToTurn(t, f);
        }
        renderTurn(t);
      }
    }
    if (ev.meta?.reservation_summary) {
      renderLiveSummary(ev.meta.reservation_summary);
    }
    return;
  }
  if (ev.type === 'reservation.summary' && ev.summary) {
    renderLiveSummary(ev.summary);
    return;
  }
  if (ev.type === 'debug.log' && ev.entry) {
    appendDebugLog(ev.entry, true);
    return;
  }
  if (ev.type === 'audio.recorded' && ev.clip) {
    const clip = ev.clip;
    if (clip.segment_id && (clip.track === 'user' || clip.track === 'shop')) {
      const key = `${clip.track}:${clip.segment_id}`;
      const existing = turnMap.get(key);
      if (existing) {
        attachAudioToTurn(existing, clip.filename);
        renderTurn(existing);
      }
    }
    return;
  }

  if (ev.type === 'audio.processed' && ev.track === 'user') { micCapture?.buffer.ack(ev.window_id, ev.sequence, ev.reason); return; }
  if (ev.type === 'audio.consume' && ev.track === 'user') { micCapture?.buffer.consume(ev.window_id, ev.through_samples); return; }
  if (ev.type === 'audio.discard' && ev.track === 'user') { micCapture?.buffer.discard(ev.window_id); return; }
  if (ev.type === 'mock_shop.thinking') { setStatus('가상 매장 직원이 답을 생각하고 있어요…', 'live'); return; }
  if (ev.type === 'mock_shop.spoke') { setStatus('매장 직원이 8 kHz 전화 음성으로 말하고 있어요…', 'live'); pollStats(); return; }
  if (ev.type === 'phone.attached') { setStatus('전화 회선 연결됨', 'live'); pollStats(); return; }
  if (ev.type === 'phone.detached') { setStatus('전화 회선 분리됨', 'warn'); pollStats(); return; }
  if (ev.type === 'phone.status') { setStatus(`통화 상태: ${ev.status}`); pollStats(); return; }
  if (ev.type === 'recovery') {
    if (ev.track === 'user') {
      userTranslating = false;
      activeOutboundSeqs.clear();
    }
    showError(ev.message ?? '통역 복구 안내가 도착했습니다.');
    return;
  }
  if (ev.type === 'error') { cleanup(ev.message || '전화 브리지 오류가 발생했습니다.'); return; }
  if (ev.type === 'playback.clear') {
    userTranslating = false;
    activeOutboundSeqs.clear();
    if (ev.reason === 'barge_in') {
      setStatus('자동 끼어들기 · 이전 일본어 송출 중단 후 새 발화 듣는 중', 'live');
    }
    return;
  }
  if (ev.type === 'chunk.wait') { setStatus(ev.reason === 'meaning_incomplete' ? '뒷말을 기다리고 있어요 (W)' : '원문 안정화 확인 중', 'live'); return; }
  if (ev.type === 'chunk.decision') {
    const fastTag = ev.fast_path ? ' · 규칙 즉시' : '';
    setStatus(`${ev.track === 'shop' ? '매장 일본어' : '내 한국어'} 판단: ${ev.label === 'R' ? '의미 완결 (R)' : '계속 듣기 (W)'}${fastTag}`, 'live');
    return;
  }

  if (ev.type === 'transcript' || ev.type === 'source.commit') {
    const turn = getOrCreateTurn(ev.track, ev.window_id);
    turn.original = ev.text || turn.original;
    if (ev.audio_file) attachAudioToTurn(turn, ev.audio_file);
    if (Array.isArray(ev.warnings)) turn.warnings = ev.warnings;
    else if (ev.type === 'transcript') turn.warnings = [];
    if (ev.type === 'source.commit') {
      if (ev.track === 'user') userTranslating = true;
      turn.status = '안정된 의미 구간 확정 (R)';
      turn.stateTone = 'pending';
    } else {
      turn.status = `인식 ${ev.latency_ms ?? '—'}ms · 잠정 원문`;
      turn.stateTone = 'pending';
    }
    renderTurn(turn);
  } else if (ev.type === 'caption.update') {
    const turn = getOrCreateTurn('shop', ev.segment_id);
    turn.translated = ev.text || '';
    turn.provisional = Boolean(ev.provisional);
    turn.warnings = Array.isArray(ev.warnings) ? ev.warnings : [];
    turn.status = ev.provisional ? '잠정 한국어 번역 (수정 가능)' : '확정 한국어 번역';
    turn.stateTone = ev.provisional ? 'pending' : 'done';
    renderTurn(turn);
  } else if (ev.type === 'caption.invalidate') {
    const turn = getOrCreateTurn('shop', ev.segment_id);
    turn.translated = '원문 수정 · 다시 번역 중…';
    turn.provisional = true;
    turn.warnings = [];
    turn.status = '원문 수정 · 재번역';
    turn.stateTone = 'pending';
    renderTurn(turn);
  } else if (ev.type === 'tts.request') {
    const turn = getOrCreateTurn('user', ev.segment_id);
    if (ev.source_text) turn.original = ev.source_text;
    turn.translated = ev.full_text || ev.text || turn.translated;
    const isFinal = ev.final_chunk !== false;
    if (ev.sequence !== undefined && ev.sequence !== null) activeOutboundSeqs.add(ev.sequence);
    if (isFinal) userTranslating = false;
    turn.provisional = !isFinal;
    if (Array.isArray(ev.warnings)) turn.warnings = ev.warnings;
    else if (isFinal) turn.warnings = [];
    turn.status = isFinal ? '8 kHz PCMU 합성·송출 대기' : '절 단위 조기 송출 중 (스트리밍)';
    turn.stateTone = 'pending';
    renderTurn(turn);
  } else if (ev.type === 'playback.started') {
    const turn = getOrCreateTurn('user', ev.segment_id);
    if (ev.source_text) turn.original = ev.source_text;
    if (ev.full_text) turn.translated = ev.full_text;
    else if (ev.text && !turn.translated) turn.translated = ev.text;
    if (ev.audio_file) attachAudioToTurn(turn, ev.audio_file);
    turn.provisional = ev.final_chunk === false;
    turn.status = `전화 회선으로 송출 중 (${ev.pcmu_bytes ?? 0}B PCMU)`;
    turn.stateTone = 'pending';
    renderTurn(turn);
  } else if (ev.type === 'playback.completed') {
    const turn = getOrCreateTurn('user', ev.segment_id);
    if (ev.sequence !== undefined && ev.sequence !== null) activeOutboundSeqs.delete(ev.sequence);
    const isFinal = ev.final_chunk !== false;
    turn.provisional = !isFinal;
    turn.status = isFinal ? '매장에 전달 완료 (mark 확인)' : '앞 절 전달 완료 · 다음 절 송출 중';
    turn.stateTone = isFinal ? 'done' : 'pending';
    renderTurn(turn);
    pollStats();
  } else if (ev.type === 'playback.cancelled') {
    const turn = getOrCreateTurn('user', ev.segment_id);
    userTranslating = false;
    activeOutboundSeqs.clear();
    turn.provisional = false;
    turn.status = '일본어 송출 중단됨 (clear)';
    turn.stateTone = 'cancelled';
    renderTurn(turn);
    pollStats();
  }
}

async function sendMicWindow(callId, meta, wav) {
  const res = await fetch(`/api/phone/calls/${callId}/audio`, {
    method: 'POST',
    headers: {
      'Content-Type': 'audio/wav',
      'X-Window-ID': meta.window_id,
      'X-Sequence': String(meta.sequence),
      'X-Quiet-MS': String(meta.quiet_ms),
    },
    body: wav,
  });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || '마이크 오디오 전송에 실패했습니다.');
  }
}

async function startCall() {
  if (!isTestMode() && !config.real_phone_ready) {
    showError('실제 전화 회선(Twilio/SIP) 연동 전에는 테스트 모드에서만 통화를 시작할 수 있습니다.');
    return;
  }
  busy = true;
  showError('');
  setStatus('모의 매장 전화 연결 중…', 'warn');
  refreshControls();
  try {
    let micStream = null;
    if ($('use-mic').checked) {
      const id = $('phone-mic').value;
      micStream = await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
          ...(id ? { deviceId: { exact: id } } : {}),
        },
      });
      await listMics();
    }
    const res = await fetch('/api/phone/calls', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        auto_greeting: $('auto-greeting').checked,
        auto_barge_in: $('auto-barge-in').checked,
        mock_shop_enabled: $('mock-shop-enabled').checked,
        shop_scenario: $('shop-scenario').value,
        shop_situation: $('shop-situation').value,
      }),
    });
    const data = await res.json();
    if (!res.ok) {
      micStream?.getTracks().forEach(t => t.stop());
      throw new Error(data.error || '통화 세션을 시작하지 못했습니다.');
    }
    call = data;
    lastCallId = data.id;
    userTranslating = false;
    activeOutboundSeqs.clear();
    bargeInInFlight = false;
    turnMap.clear();
    debugLogs = [];
    debugSeenSeq.clear();
    resetModuleCounters();
    $('badge-turns').textContent = '0';
    $('badge-logs').textContent = '0';
    $('phone-conversation').replaceChildren();
    renderLiveSummary(null);
    renderDebugLogs();
    renderStats(call);

    events = new EventSource(`/api/phone/calls/${call.id}/events`);
    events.onmessage = event => handleEvent(JSON.parse(event.data));
    events.onerror = () => { if (call) setStatus('이벤트 스트림 재연결 중…', 'warn'); };

    if (micStream) {
      const activeId = call.id;
      micCapture = await captureContinuous({
        stream: micStream,
        track: 'user',
        onError: msg => cleanup(msg),
        onLevel: level => { $('phone-user-level').style.width = `${Math.round(level * 100)}%`; },
        shouldBargeIn: () => Boolean(call) && call.id === activeId && $('auto-barge-in').checked && !bargeInInFlight && (userTranslating || activeOutboundSeqs.size > 0),
        onBargeIn: () => triggerAutoBargeIn(activeId),
        onWindow: (meta, wav) => {
          if (!call || call.id !== activeId) return;
          sendMicWindow(activeId, meta, wav).catch(err => { if (call?.id === activeId) showError(err.message); });
        },
      });
    }
    statsTimer = setInterval(pollStats, 1200);
    setStatus('통화 진행 중 · 한국어로 말해 보세요', 'live');
    loadHistoryList(false);
  } catch (err) {
    await cleanup(err.name === 'NotAllowedError' ? '마이크 권한을 허용해 주세요.' : err.message);
  } finally {
    busy = false;
    refreshControls();
  }
}

async function triggerAutoBargeIn(activeId) {
  if (!call || call.id !== activeId || bargeInInFlight) return;
  bargeInInFlight = true;
  userTranslating = false;
  activeOutboundSeqs.clear();
  // /stop이 서버에 반영되기 전에 새 윈도우가 먼저 도착하지 않도록 잠시만 전송을 보류한다(앞부분 음성은 유지).
  micCapture?.buffer.pauseSending();
  setStatus('자동 끼어들기 · 이전 일본어 송출 중단 중…', 'live');
  try {
    const command_id = `phone-barge-${++stopSeq}`;
    await fetch(`/api/phone/calls/${activeId}/stop`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ command_id, reason: 'barge_in' }),
    });
  } catch {} finally {
    bargeInInFlight = false;
    if (call?.id === activeId) micCapture?.buffer.resumeSending();
  }
}

async function stopOutput() {
  if (!call) return;
  userTranslating = false;
  activeOutboundSeqs.clear();
  micCapture?.buffer.discard();
  const command_id = `phone-stop-${++stopSeq}`;
  const res = await fetch(`/api/phone/calls/${call.id}/stop`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ command_id, reason: 'user_requested' }),
  });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    showError(data.error || '송출 중단에 실패했습니다.');
  }
}

async function endCall() {
  if (!call) return;
  busy = true;
  refreshControls();
  const id = call.id;
  try {
    await fetch(`/api/phone/calls/${id}/end`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
  } catch {}
  await cleanup('');
  busy = false;
  refreshControls();
  selectedHistoryId = id;
  await loadHistoryList(false);
  if (!$('panel-history').hidden) {
    await selectHistorySession(id);
  }
}

async function cleanup(message = '') {
  clearInterval(statsTimer);
  statsTimer = null;
  call = null;
  userTranslating = false;
  activeOutboundSeqs.clear();
  bargeInInFlight = false;
  events?.close();
  events = null;
  const oldMic = micCapture;
  micCapture = null;
  if (oldMic) await oldMic.cancel().catch(() => {});
  $('phone-user-level').style.width = '0%';
  setStatus(message ? '통화 중지' : '통화 종료', message ? 'warn' : '');
  if (message) showError(message);
  refreshControls();
  loadHistoryList(false);
}

async function triggerShopSay(text) {
  if (!call) return;
  showError('');
  const res = await fetch(`/api/phone/calls/${call.id}/shop-say`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text }),
  });
  const data = await res.json();
  if (!res.ok) showError(data.error || '점원 음성 주입에 실패했습니다.');
}

async function uploadWav(kind, input) {
  const file = input.files[0];
  input.value = '';
  if (!file || !call) return;
  showError('');
  const path = kind === 'phone' ? `/api/phone/calls/${call.id}/inject-phone` : `/api/phone/calls/${call.id}/inject-user`;
  const res = await fetch(path, { method: 'POST', headers: { 'Content-Type': 'audio/wav' }, body: await file.arrayBuffer() });
  const data = await res.json();
  if (!res.ok) showError(data.error || 'WAV 오디오 주입에 실패했습니다.');
}

// 첫 방문에서는 대화 화면만 깔끔히 보이도록 디버깅 패널을 꺼 둔다.
try {
  $('toggle-debug-mode').checked = localStorage.getItem(DEBUG_PREF_KEY) === '1';
} catch {}

$('tab-btn-main').addEventListener('click', () => switchTab('main'));
$('tab-btn-history').addEventListener('click', () => switchTab('history'));
$('toggle-debug-mode').addEventListener('change', () => {
  try { localStorage.setItem(DEBUG_PREF_KEY, isDebugEnabled() ? '1' : '0'); } catch {}
  applyModeUI();
});
$('toggle-test-mode').addEventListener('change', applyModeUI);
$('phone-start').addEventListener('click', startCall);
$('phone-end').addEventListener('click', endCall);
$('phone-stop-output').addEventListener('click', stopOutput);
$('phone-check').addEventListener('click', checkHealth);
$('phone-model').addEventListener('change', refreshControls);
$('phone-switch-model').addEventListener('click', switchModel);
$('mock-shop-enabled').addEventListener('change', refreshControls);
$('shop-scenario').addEventListener('change', syncScenarioDescription);
$('inject-phone-wav').addEventListener('change', () => uploadWav('phone', $('inject-phone-wav')));
$('inject-user-wav').addEventListener('change', () => uploadWav('user', $('inject-user-wav')));
$('debug-filter-module').addEventListener('change', renderDebugLogs);
$('debug-filter-track').addEventListener('change', renderDebugLogs);
$('debug-filter-query').addEventListener('input', renderDebugLogs);
$('debug-hide-ack').addEventListener('change', renderDebugLogs);
$('history-refresh').addEventListener('click', () => loadHistoryList(true));
$('history-search').addEventListener('input', renderHistorySidebar);
window.addEventListener('pagehide', () => {
  if (call) navigator.sendBeacon?.(`/api/phone/calls/${call.id}/end`, '{}');
});

initPipelineBoard();
applyModeUI();
await loadConfig();
await listMics();
await checkHealth();
await loadHistoryList(false);
