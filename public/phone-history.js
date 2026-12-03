// phone-history.js는 /phone 화면의 통화 이력 사이드바, WAV 파형 렌더링, 세션 상세 보기를 담당한다.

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

export function createHistoryController({
  $,
  modules,
  summaryStatusLabels,
  buildSummaryGridItems,
  buildTurnElement,
  buildCommEntryElement,
  audioURL,
  logURL,
}) {
  const state = {
    sessions: [],
    selectedId: null,
    audioCtx: null,
  };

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
      if (!state.audioCtx) state.audioCtx = new (window.AudioContext || window.webkitAudioContext)();
      const decoded = await state.audioCtx.decodeAudioData(buf.slice(0));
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

  function renderDetail(detail) {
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

    if (meta.reservation_summary) {
      const sumSec = document.createElement('section');
      sumSec.className = 'history-section';
      const status = summaryStatusLabels[meta.reservation_summary.status] ? meta.reservation_summary.status : 'unconfirmed';
      const sumH3 = document.createElement('h3');
      const sumTitle = document.createElement('span');
      sumTitle.textContent = '예약 정보 메모 (참고용 요약)';
      const sumBadge = document.createElement('span');
      sumBadge.className = `summary-badge status-${status}`;
      sumBadge.textContent = summaryStatusLabels[status];
      sumH3.append(sumTitle, sumBadge);
      const dl = document.createElement('dl');
      dl.className = 'summary-grid';
      dl.append(...buildSummaryGridItems(meta.reservation_summary));
      sumSec.append(sumH3, dl);
      frag.append(sumSec);
    }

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

    const logSec = document.createElement('section');
    logSec.className = 'history-section';
    const logH3 = document.createElement('h3');
    const logTitle = document.createElement('span');
    logTitle.textContent = `저장된 모듈 통신 파일 로그 (${logs.length}건)`;
    const modSel = document.createElement('select');
    modSel.style.cssText = 'width:auto;padding:5px 8px;font-size:12px';
    for (const [val, lbl] of [['', '전체 모듈'], ...modules.map(m => [m.id, m.label])]) {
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

  async function select(callId) {
    state.selectedId = callId;
    renderSidebar();
    try {
      const res = await fetch(`/api/phone/history/${encodeURIComponent(callId)}`);
      if (!res.ok) throw new Error('불러오기 실패');
      const detail = await res.json();
      renderDetail(detail);
    } catch {
      renderDetail(null);
    }
  }

  function renderSidebar() {
    const list = $('history-list');
    const q = $('history-search').value.trim().toLowerCase();
    $('badge-history').textContent = String(state.sessions.length);
    const filtered = state.sessions.filter(s => {
      if (!q) return true;
      return `${s.id} ${s.shop_scenario || ''} ${s.model || ''} ${s.status || ''}`.toLowerCase().includes(q);
    });
    if (filtered.length === 0) {
      list.replaceChildren();
      const p = document.createElement('p');
      p.className = 'empty';
      p.style.cssText = 'padding:18px 8px;font-size:12px';
      p.textContent = state.sessions.length === 0
        ? '저장된 통화 이력이 아직 없습니다. 통화를 시작하면 자동으로 파일 로그와 녹음 WAV가 저장됩니다.'
        : '검색 조건과 일치하는 통화 이력이 없습니다.';
      list.append(p);
      return;
    }
    list.replaceChildren(...filtered.map(s => {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = `history-item${s.id === state.selectedId ? ' selected' : ''}`;
      const top = document.createElement('div');
      top.className = 'history-item-top';
      const id = document.createElement('span');
      id.className = 'history-item-id';
      id.textContent = s.id;
      const badge = document.createElement('span');
      badge.className = `turn-state ${s.status === 'in-progress' ? 'pending' : s.status === 'interrupted' ? 'cancelled' : 'done'}`;
      badge.textContent = s.status === 'in-progress' ? '진행 중' : s.status === 'interrupted' ? '중단됨' : '종료됨';
      top.append(id, badge);

      const meta = document.createElement('div');
      meta.className = 'history-item-meta';
      const modeTag = s.mock_shop_enabled ? `테스트(${s.shop_scenario || 'mock'})` : '수동/실제';
      meta.textContent = `${formatTime(s.started_at)} · ${modeTag} · 대화 ${s.turn_count ?? 0} · 로그 ${s.log_count ?? 0} · WAV ${s.audio_count ?? 0}`;
      btn.append(top, meta);
      btn.addEventListener('click', () => select(s.id));
      return btn;
    }));
  }

  async function load(autoSelect = false) {
    try {
      const res = await fetch('/api/phone/history');
      if (!res.ok) return;
      const data = await res.json();
      state.sessions = Array.isArray(data.sessions) ? data.sessions : [];
      renderSidebar();
      if (autoSelect && state.sessions.length > 0 && (!state.selectedId || !state.sessions.some(s => s.id === state.selectedId))) {
        await select(state.sessions[0].id);
      }
    } catch {}
  }

  return {
    load,
    select,
    renderSidebar,
    setSelectedId(id) {
      state.selectedId = id;
    },
  };
}
