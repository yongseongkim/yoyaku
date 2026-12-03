import { captureContinuous } from './continuous-audio.js';
import { createHistoryController } from './phone-history.js';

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

const callState = {
  active: null,
  lastId: null,
  events: null,
  micCapture: null,
  statsTimer: null,
  stopSeq: 0,
  busy: false,
  userTranslating: false,
  activeOutboundSeqs: new Set(),
  bargeInInFlight: false,
  turnMap: new Map(),
};

const envState = {
  services: {},
  config: { real_phone_ready: false },
  modelState: {},
  models: [],
  managedModels: false,
  modelSwitching: false,
};

const debugState = {
  logs: [],
  seenSeq: new Set(),
  moduleCounts: Object.fromEntries(MODULES.map(m => [m.id, { in: 0, out: 0 }])),
  moduleTimers: {},
};

function activeCallId() {
  return callState.active?.id || callState.lastId;
}

function isTestMode() {
  // 실제 전화 회선(Twilio/SIP) 연동 전에는 항상 테스트 모드 ON으로 고정한다.
  if (!envState.config.real_phone_ready) return true;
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
  if (name === 'history') historyUI.load(true);
}

function applyModeUI() {
  const realReady = Boolean(envState.config.real_phone_ready);
  const testToggle = $('toggle-test-mode');
  if (!realReady) {
    testToggle.checked = true;
    testToggle.disabled = true;
    testToggle.setAttribute('aria-disabled', 'true');
  } else {
    testToggle.disabled = Boolean(callState.active);
    testToggle.setAttribute('aria-disabled', String(Boolean(callState.active)));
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
  debugState.moduleCounts = Object.fromEntries(MODULES.map(m => [m.id, { in: 0, out: 0 }]));
  for (const m of MODULES) {
    const el = $(`mod-count-${m.id}`);
    if (el) el.textContent = '송 0 · 수 0';
    $(`mod-node-${m.id}`)?.classList.remove('active');
  }
}

function pulseModule(id, dir) {
  if (!debugState.moduleCounts[id]) return;
  debugState.moduleCounts[id][dir]++;
  const countEl = $(`mod-count-${id}`);
  if (countEl) countEl.textContent = `송 ${debugState.moduleCounts[id].out} · 수 ${debugState.moduleCounts[id].in}`;
  const node = $(`mod-node-${id}`);
  if (node) {
    node.classList.add('active');
    clearTimeout(debugState.moduleTimers[id]);
    debugState.moduleTimers[id] = setTimeout(() => node.classList.remove('active'), 900);
  }
}

function refreshControls() {
  const active = Boolean(callState.active);
  const testOn = isTestMode();
  const canStart = !active && !callState.busy && !envState.modelSwitching && Boolean(envState.services.live) && (testOn || Boolean(envState.config.real_phone_ready));
  $('phone-start').disabled = !canStart;
  $('phone-end').disabled = !active || callState.busy;
  $('phone-stop-output').disabled = !active;
  $('mock-shop-enabled').disabled = active || !envState.config.mock_shop_ready;
  $('shop-scenario').disabled = active || !$('mock-shop-enabled').checked;
  $('shop-situation').disabled = active || !$('mock-shop-enabled').checked;
  $('phone-mic').disabled = active;
  $('use-mic').disabled = active;
  $('auto-greeting').disabled = active;
  $('phone-check').disabled = active || envState.modelSwitching;
  $('phone-model').disabled = active || callState.busy || envState.modelSwitching || !envState.managedModels;
  const chosenModel = envState.models.find(m => m.id === $('phone-model').value);
  $('phone-switch-model').disabled = active || callState.busy || envState.modelSwitching || !envState.managedModels
    || !chosenModel || !chosenModel.installed || Boolean(chosenModel.translation_only)
    || chosenModel.id === envState.modelState.active;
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
    envState.modelState = data;
    envState.models = Array.isArray(data.models) ? data.models : [];
    envState.managedModels = true;
    const chosen = data.active ?? data.target ?? envState.models.find(m => m.id === $('phone-model').value && m.installed && !m.translation_only)?.id ?? data.default;
    $('phone-model').replaceChildren(...envState.models.map(m => {
      const opt = document.createElement('option');
      opt.value = m.id;
      opt.textContent = `${m.name}${m.default ? ' · 기본' : ''}${m.translation_only ? ' · 번역 전용(전화 불가)' : ''}${m.installed ? '' : ' · 미설치'}`;
      // 번역 전용 모델이 이미 실행 중이면 현재 상태를 표시하되, 다른 번역 전용·미설치 모델로의 전환은 막는다.
      opt.disabled = (!m.installed || Boolean(m.translation_only)) && m.id !== data.active;
      return opt;
    }));
    if (chosen) $('phone-model').value = chosen;
    const activeName = envState.models.find(m => m.id === data.active)?.name ?? data.active;
    $('phone-model-status').textContent = data.state === 'ready'
      ? `활성: ${activeName} · 미설치 모델은 ./yoyaku models setup ID로 추가`
      : (data.state === 'loading' || data.state === 'stopping')
        ? '모델을 전환하고 있어요…'
        : (data.error ?? '모델을 선택해 적용하세요.');
  } catch {
    envState.managedModels = false;
    $('phone-model-status').textContent = '모델 전환을 쓰려면 ./yoyaku serve를 실행해 주세요.';
  }
  refreshControls();
}

async function switchModel() {
  const profile = $('phone-model').value;
  if (callState.active || callState.busy || envState.modelSwitching || !envState.managedModels || !profile || profile === envState.modelState.active) return;
  envState.modelSwitching = true;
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
    setStatus(`모델 전환 완료 (${envState.modelState.active || profile})`);
  } catch (err) {
    showError(err.message);
    await loadModels();
  } finally {
    envState.modelSwitching = false;
    refreshControls();
  }
}

async function checkHealth() {
  try {
    const res = await fetch('/api/health');
    envState.services = await res.json();
    $('phone-health').textContent = `모델 ${envState.services.model ?? '꺼짐'} · STT ${envState.services.languages?.includes('ja') ? '한/일 연결됨' : '확인 필요'}${envState.config.mock_shop_ready ? ' · 모의 매장 준비됨' : ''}`;
    if (!envState.services.live) showError('전화 통역과 모의 매장 테스트에는 범용 LLM과 한국어·일본어 음성 인식이 필요합니다. ./yoyaku serve를 실행해 주세요.');
    else showError('');
  } catch {
    showError('로컬 통역 서버에 연결할 수 없습니다.');
  }
  await loadModels();
  refreshControls();
}

function syncScenarioDescription() {
  const scenarios = envState.config.shop_scenarios || [];
  const chosen = scenarios.find(s => s.id === $('shop-scenario').value);
  if (chosen) $('shop-situation').value = chosen.situation;
}

async function loadConfig() {
  try {
    const res = await fetch('/api/phone/config');
    if (!res.ok) return;
    envState.config = await res.json();
    if (Array.isArray(envState.config.shop_scenarios)) {
      $('shop-scenario').replaceChildren(...envState.config.shop_scenarios.map(s => {
        const opt = document.createElement('option');
        opt.value = s.id;
        opt.textContent = s.title;
        return opt;
      }));
      syncScenarioDescription();
    }
    if (Array.isArray(envState.config.shop_samples)) {
      $('shop-sample-buttons').replaceChildren(...envState.config.shop_samples.map(sample => {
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
  if (!callState.turnMap.has(key)) {
    callState.turnMap.set(key, {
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
  return callState.turnMap.get(key);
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
  $('badge-turns').textContent = String(callState.turnMap.size);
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
  const filtered = debugState.logs.filter(matchesDebugFilter);
  if (filtered.length === 0) {
    list.replaceChildren();
    const p = document.createElement('p');
    p.className = 'empty';
    p.textContent = debugState.logs.length === 0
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
  if (!entry || debugState.seenSeq.has(entry.seq)) return;
  debugState.seenSeq.add(entry.seq);
  debugState.logs.push(entry);
  if (debugState.logs.length > 2000) debugState.logs.shift();
  $('badge-logs').textContent = String(debugState.logs.length);
  if (livePulse) {
    pulseModule(entry.from, 'out');
    pulseModule(entry.to, 'in');
  } else {
    if (debugState.moduleCounts[entry.from]) debugState.moduleCounts[entry.from].out++;
    if (debugState.moduleCounts[entry.to]) debugState.moduleCounts[entry.to].in++;
    for (const id of [entry.from, entry.to]) {
      const el = $(`mod-count-${id}`);
      if (el && debugState.moduleCounts[id]) el.textContent = `송 ${debugState.moduleCounts[id].out} · 수 ${debugState.moduleCounts[id].in}`;
    }
  }
  if (isDebugEnabled() && matchesDebugFilter(entry)) {
    const list = $('debug-log-list');
    list.querySelector('.empty')?.remove();
    list.append(buildCommEntryElement(entry, activeCallId()));
    if ($('debug-autoscroll').checked) list.scrollTop = list.scrollHeight;
  }
}

const historyUI = createHistoryController({
  $,
  modules: MODULES,
  summaryStatusLabels: SUMMARY_STATUS_LABELS,
  buildSummaryGridItems,
  buildTurnElement,
  buildCommEntryElement,
  audioURL,
  logURL,
});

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
  if (!callState.active) return;
  try {
    const res = await fetch(`/api/phone/calls/${callState.active.id}`);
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
    if (callState.turnMap.size === 0 && Array.isArray(ev.meta?.turns)) {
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
      const existing = callState.turnMap.get(key);
      if (existing) {
        attachAudioToTurn(existing, clip.filename);
        renderTurn(existing);
      }
    }
    return;
  }

  if (ev.type === 'audio.processed' && ev.track === 'user') { callState.micCapture?.buffer.ack(ev.window_id, ev.sequence, ev.reason); return; }
  if (ev.type === 'audio.consume' && ev.track === 'user') { callState.micCapture?.buffer.consume(ev.window_id, ev.through_samples); return; }
  if (ev.type === 'audio.discard' && ev.track === 'user') { callState.micCapture?.buffer.discard(ev.window_id); return; }
  if (ev.type === 'mock_shop.thinking') { setStatus('가상 매장 직원이 답을 생각하고 있어요…', 'live'); return; }
  if (ev.type === 'mock_shop.spoke') { setStatus('매장 직원이 8 kHz 전화 음성으로 말하고 있어요…', 'live'); pollStats(); return; }
  if (ev.type === 'phone.attached') { setStatus('전화 회선 연결됨', 'live'); pollStats(); return; }
  if (ev.type === 'phone.detached') { setStatus('전화 회선 분리됨', 'warn'); pollStats(); return; }
  if (ev.type === 'phone.status') { setStatus(`통화 상태: ${ev.status}`); pollStats(); return; }
  if (ev.type === 'recovery') {
    if (ev.track === 'user') {
      callState.userTranslating = false;
      callState.activeOutboundSeqs.clear();
    }
    showError(ev.message ?? '통역 복구 안내가 도착했습니다.');
    return;
  }
  if (ev.type === 'error') { cleanup(ev.message || '전화 브리지 오류가 발생했습니다.'); return; }
  if (ev.type === 'playback.clear') {
    callState.userTranslating = false;
    callState.activeOutboundSeqs.clear();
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
      if (ev.track === 'user') callState.userTranslating = true;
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
    if (ev.sequence !== undefined && ev.sequence !== null) callState.activeOutboundSeqs.add(ev.sequence);
    if (isFinal) callState.userTranslating = false;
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
    if (ev.sequence !== undefined && ev.sequence !== null) callState.activeOutboundSeqs.delete(ev.sequence);
    const isFinal = ev.final_chunk !== false;
    turn.provisional = !isFinal;
    turn.status = isFinal ? '매장에 전달 완료 (mark 확인)' : '앞 절 전달 완료 · 다음 절 송출 중';
    turn.stateTone = isFinal ? 'done' : 'pending';
    renderTurn(turn);
    pollStats();
  } else if (ev.type === 'playback.cancelled') {
    const turn = getOrCreateTurn('user', ev.segment_id);
    callState.userTranslating = false;
    callState.activeOutboundSeqs.clear();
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
  if (!isTestMode() && !envState.config.real_phone_ready) {
    showError('실제 전화 회선(Twilio/SIP) 연동 전에는 테스트 모드에서만 통화를 시작할 수 있습니다.');
    return;
  }
  callState.busy = true;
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
    callState.active = data;
    callState.lastId = data.id;
    callState.userTranslating = false;
    callState.activeOutboundSeqs.clear();
    callState.bargeInInFlight = false;
    callState.turnMap.clear();
    debugState.logs = [];
    debugState.seenSeq.clear();
    resetModuleCounters();
    $('badge-turns').textContent = '0';
    $('badge-logs').textContent = '0';
    $('phone-conversation').replaceChildren();
    renderLiveSummary(null);
    renderDebugLogs();
    renderStats(callState.active);

    callState.events = new EventSource(`/api/phone/calls/${callState.active.id}/events`);
    callState.events.onmessage = event => handleEvent(JSON.parse(event.data));
    callState.events.onerror = () => { if (callState.active) setStatus('이벤트 스트림 재연결 중…', 'warn'); };

    if (micStream) {
      const activeId = callState.active.id;
      callState.micCapture = await captureContinuous({
        stream: micStream,
        track: 'user',
        onError: msg => cleanup(msg),
        onLevel: level => { $('phone-user-level').style.width = `${Math.round(level * 100)}%`; },
        shouldBargeIn: () => Boolean(callState.active) && callState.active.id === activeId && $('auto-barge-in').checked && !callState.bargeInInFlight && (callState.userTranslating || callState.activeOutboundSeqs.size > 0),
        onBargeIn: () => triggerAutoBargeIn(activeId),
        onWindow: (meta, wav) => {
          if (!callState.active || callState.active.id !== activeId) return;
          sendMicWindow(activeId, meta, wav).catch(err => { if (callState.active?.id === activeId) showError(err.message); });
        },
      });
    }
    callState.statsTimer = setInterval(pollStats, 1200);
    setStatus('통화 진행 중 · 한국어로 말해 보세요', 'live');
    historyUI.load(false);
  } catch (err) {
    await cleanup(err.name === 'NotAllowedError' ? '마이크 권한을 허용해 주세요.' : err.message);
  } finally {
    callState.busy = false;
    refreshControls();
  }
}

async function triggerAutoBargeIn(activeId) {
  if (!callState.active || callState.active.id !== activeId || callState.bargeInInFlight) return;
  callState.bargeInInFlight = true;
  callState.userTranslating = false;
  callState.activeOutboundSeqs.clear();
  // /stop이 서버에 반영되기 전에 새 윈도우가 먼저 도착하지 않도록 잠시만 전송을 보류한다(앞부분 음성은 유지).
  callState.micCapture?.buffer.pauseSending();
  setStatus('자동 끼어들기 · 이전 일본어 송출 중단 중…', 'live');
  try {
    const command_id = `phone-barge-${++callState.stopSeq}`;
    await fetch(`/api/phone/calls/${activeId}/stop`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ command_id, reason: 'barge_in' }),
    });
  } catch {} finally {
    callState.bargeInInFlight = false;
    if (callState.active?.id === activeId) callState.micCapture?.buffer.resumeSending();
  }
}

async function stopOutput() {
  if (!callState.active) return;
  callState.userTranslating = false;
  callState.activeOutboundSeqs.clear();
  callState.micCapture?.buffer.discard();
  const command_id = `phone-stop-${++callState.stopSeq}`;
  const res = await fetch(`/api/phone/calls/${callState.active.id}/stop`, {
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
  if (!callState.active) return;
  callState.busy = true;
  refreshControls();
  const id = callState.active.id;
  try {
    await fetch(`/api/phone/calls/${id}/end`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
  } catch {}
  await cleanup('');
  callState.busy = false;
  refreshControls();
  historyUI.setSelectedId(id);
  await historyUI.load(false);
  if (!$('panel-history').hidden) {
    await historyUI.select(id);
  }
}

async function cleanup(message = '') {
  clearInterval(callState.statsTimer);
  callState.statsTimer = null;
  callState.active = null;
  callState.userTranslating = false;
  callState.activeOutboundSeqs.clear();
  callState.bargeInInFlight = false;
  callState.events?.close();
  callState.events = null;
  const oldMic = callState.micCapture;
  callState.micCapture = null;
  if (oldMic) await oldMic.cancel().catch(() => {});
  $('phone-user-level').style.width = '0%';
  setStatus(message ? '통화 중지' : '통화 종료', message ? 'warn' : '');
  if (message) showError(message);
  refreshControls();
  historyUI.load(false);
}

async function triggerShopSay(text) {
  if (!callState.active) return;
  showError('');
  const res = await fetch(`/api/phone/calls/${callState.active.id}/shop-say`, {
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
  if (!file || !callState.active) return;
  showError('');
  const path = kind === 'phone' ? `/api/phone/calls/${callState.active.id}/inject-phone` : `/api/phone/calls/${callState.active.id}/inject-user`;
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
$('history-refresh').addEventListener('click', () => historyUI.load(true));
$('history-search').addEventListener('input', historyUI.renderSidebar);
window.addEventListener('pagehide', () => {
  if (callState.active) navigator.sendBeacon?.(`/api/phone/calls/${callState.active.id}/end`, '{}');
});

initPipelineBoard();
applyModeUI();
await loadConfig();
await listMics();
await checkHealth();
await historyUI.load(false);
