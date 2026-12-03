import test from 'node:test';
import assert from 'node:assert/strict';

import { ContinuousAudioBuffer } from './continuous-audio.js';
import { SpeechQueue } from './speech-queue.js';

function makeTone(samples, amp = 0.25) {
  const buf = new Float32Array(samples);
  for (let i = 0; i < samples; i++) {
    buf[i] = Math.sin((2 * Math.PI * 600 * i) / 16000) * amp;
  }
  return buf;
}

function makeSilence(samples) {
  return new Float32Array(samples);
}

test('ContinuousAudioBuffer emits low-latency canonical 16kHz WAV and respects ack/consume', () => {
  const emitted = [];
  const buf = new ContinuousAudioBuffer({
    track: 'user',
    onWindow: (meta, wav) => emitted.push({ meta, wav }),
  });

  // 무음은 프리버퍼에만 쌓이고 전송되지 않아야 한다.
  for (let i = 0; i < 4; i++) buf.add(makeSilence(1600));
  assert.equal(emitted.length, 0);

  // 저지연 기본값(minAudioMs=450, intervalMs=350)에서 유성 500ms 누적 시 첫 윈도우가 전송된다.
  const voice100 = makeTone(1600);
  for (let i = 0; i < 5; i++) buf.add(voice100);
  assert.equal(emitted.length, 1);
  const first = emitted[0];
  assert.equal(first.meta.window_id, 'user-1');
  assert.equal(first.meta.sequence, 1);
  assert.ok(first.meta.samples >= 7200);

  // RIFF/WAVE 16kHz mono PCM16 헤더 검증
  const view = new DataView(first.wav);
  assert.equal(String.fromCharCode(view.getUint8(0), view.getUint8(1), view.getUint8(2), view.getUint8(3)), 'RIFF');
  assert.equal(String.fromCharCode(view.getUint8(8), view.getUint8(9), view.getUint8(10), view.getUint8(11)), 'WAVE');
  assert.equal(view.getUint32(24, true), 16000);
  assert.equal(view.getUint16(22, true), 1);
  assert.equal(first.meta.samples, (first.wav.byteLength - 44) / 2);

  // in-flight 동안에는 추가 오디오가 와도 중복 전송하지 않다가 ack 후 이어서 전송한다.
  for (let i = 0; i < 4; i++) buf.add(voice100);
  assert.equal(emitted.length, 1);
  buf.ack('user-1', 1, 'processed');
  assert.equal(emitted.length, 2);
  assert.equal(emitted[1].meta.window_id, 'user-1');
  assert.equal(emitted[1].meta.sequence, 2);

  // 앞부분 일부 샘플만 consume하면 남은 뒷부분 유성 오디오로 user-2를 즉시 이어서 보낸다.
  const ok = buf.consume('user-1', 8000);
  assert.equal(ok, true);
  assert.equal(buf.id, 'user-2');
  assert.equal(emitted.length, 3);
  assert.equal(emitted[2].meta.window_id, 'user-2');
  assert.equal(emitted[2].meta.sequence, 1);
});

test('ContinuousAudioBuffer auto barge-in preserves audio across pauseSending/resumeSending', () => {
  const emitted = [];
  let outboundActive = true;
  let bargeIns = 0;
  let buf;
  buf = new ContinuousAudioBuffer({
    track: 'user',
    bargeInMs: 200,
    onWindow: (meta, wav) => emitted.push({ meta, wav }),
    shouldBargeIn: () => outboundActive,
    onBargeIn: () => {
      bargeIns++;
      outboundActive = false;
      buf.pauseSending();
    },
  });

  // 먼저 기존 윈도우(user-1)가 전송된 상태를 만든다.
  const voice100 = makeTone(1600, 0.25);
  outboundActive = false;
  for (let i = 0; i < 5; i++) buf.add(voice100);
  assert.equal(emitted.length, 1);
  assert.equal(emitted[0].meta.window_id, 'user-1');

  // 일본어 송출이 활성화된 상태에서 사용자가 200ms 이상 말하면 자동 끼어들기가 발동한다.
  outboundActive = true;
  buf.add(voice100);
  buf.add(voice100);
  assert.equal(bargeIns, 1);
  assert.equal(buf.id, 'user-2', 'reopenWindow should increment window ID without dropping buffered speech');

  // pauseSending 동안에는 전송하지 않고 오디오만 계속 쌓는다.
  buf.add(voice100);
  assert.equal(emitted.length, 1);

  // playback.clear 확인 후 resumeSending을 호출하면 보존해 둔 발화가 user-2 seq=1로 즉시 전송된다.
  buf.resumeSending();
  assert.equal(emitted.length, 2);
  assert.equal(emitted[1].meta.window_id, 'user-2');
  assert.equal(emitted[1].meta.sequence, 1);
  assert.ok(emitted[1].meta.samples >= 12800);
});

test('ContinuousAudioBuffer enforces max window limit and discard resets buffer', () => {
  let limitMessage = '';
  const buf = new ContinuousAudioBuffer({
    track: 'shop',
    maxMs: 1000,
    onWindow: () => {},
    onLimit: msg => { limitMessage = msg; },
  });
  const voice100 = makeTone(1600);
  for (let i = 0; i < 12; i++) buf.add(voice100);
  assert.ok(limitMessage.includes('20초'));

  const buf2 = new ContinuousAudioBuffer({ track: 'user', onWindow: () => {} });
  for (let i = 0; i < 3; i++) buf2.add(voice100);
  buf2.discard();
  assert.equal(buf2.id, 'user-2');
  assert.equal(buf2.frames, 0);
});

test('SpeechQueue preserves FIFO order, tracks isActive, and cancels stale generations on clear', async () => {
  const played = [];
  let releaseFirst;
  let firstStarted;
  const firstEntered = new Promise(resolve => { firstStarted = resolve; });
  const firstGate = new Promise(resolve => { releaseFirst = resolve; });

  const queue = new SpeechQueue({
    synthesize: async (text, signal) => {
      if (text === 'first') {
        firstStarted();
        await new Promise((resolve, reject) => {
          signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true });
          firstGate.then(resolve);
        });
      }
      return text;
    },
    play: async (audio, signal, effect) => {
      signal.throwIfAborted();
      played.push(`${effect.generation}:${audio}`);
    },
  });

  assert.equal(queue.isActive(), false);
  queue.enqueue({ text: 'first', generation: 0 });
  queue.enqueue({ text: 'second', generation: 0 });
  assert.equal(queue.isActive(), true);
  await firstEntered;

  // clear(1) 호출 시 진행 중인 generation 0 합성은 중단되고 대기 중이던 second도 버려져야 한다.
  queue.clear(1);
  queue.enqueue({ text: 'stale', generation: 0 });
  queue.enqueue({ text: 'fresh-1', generation: 1 });
  queue.enqueue({ text: 'fresh-2', generation: 1 });
  releaseFirst();

  // drain 완료까지 잠시 대기
  for (let i = 0; i < 50 && queue.isActive(); i++) {
    await new Promise(r => setTimeout(r, 5));
  }
  assert.equal(queue.isActive(), false);
  assert.deepEqual(played, ['1:fresh-1', '1:fresh-2']);
});
