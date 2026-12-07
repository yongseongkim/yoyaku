# Yoyaku

Yoyaku는 일본 가게에 예약할 때 점원의 말을 한국어 자막으로 보여 주고, 내가 한국어로 한 말을 일본어로 읽어 주는 Mac용 통역 앱입니다.
혼자 연습하려면 예약 대본을 고르고, 두 사람의 대화를 통역하려면 브라우저에서 각 화자의 음성 입력을 연결하세요.
실제 전화 상대가 없어도 로컬 LLM 모의 매장 직원과 8 kHz 전화 음성으로 대화하며 전화 통역을 시험할 수 있습니다.
현재는 실제 가게 번호로 전화를 걸 수 없습니다.

## 제품 요구사항

| 사용자가 하려는 일 | 앱의 동작 |
| --- | --- |
| 점원(A)의 말을 듣는 동안 뜻을 읽기 | 질문뿐 아니라 “잠시 기다려 주세요” 같은 안내와 짧은 맞장구도 한국어로 보여 줍니다. 말이 이어지면서 인식 결과가 달라지면 자막도 고칩니다. |
| 사용자(B)가 원하는 때 한국어로 답하기 | 무엇을 말하고 언제 끼어들지는 내가 정합니다. 앱은 뜻이 분명해진 구간부터 일본어로 읽어 주며, 재생 중인 음성은 직접 멈출 수 있습니다. |
| 예약 내용 확인하기 | 원문과 번역을 나란히 보고 날짜·인원·이름이 맞는지, 거절이나 정정이 빠지지 않았는지, 예약을 요청한 것인지 이미 확정한 것인지 확인합니다. |
| 실제 통화 전에 연습하기 | 대본 15개로 문장 연습을 하거나, 미리 상황을 설정한 로컬 LLM 모의 매장 직원과 8 kHz 전화 음성으로 대화하며 시험할 수 있습니다. |

## 실행 환경과 시작 방법

| 준비 항목 | 필요한 이유 |
| --- | --- |
| macOS, Go 1.25 이상, Cgo, Xcode Command Line Tools | Go가 앱과 CLI를 빌드하고 Cgo가 whisper.cpp를 연결합니다. 실행 스크립트는 프로젝트의 `.local-go/go/bin/go`를 먼저 찾고, 없으면 시스템의 `go`를 사용합니다. [Go 모듈](go.mod) · [고정 도구 체인](go-toolchain.json) |
| 최초 다운로드용 인터넷과 디스크 공간 | 기본 가중치는 Gemma 약 14.62 GB와 Whisper 약 0.49 GB입니다. 엔진·다운로드 임시 파일·빌드 캐시 공간도 필요합니다. 설치 후 음성 인식과 번역은 로컬에서 실행합니다. [모델 파일과 크기](models.json) · [엔진 버전](native-runtimes.json) |
| 메모리 | 통합 메모리 48 GiB인 M4 Pro에서 기본 모델로 짧은 대화를 통역했을 때, Go 앱과 모델 서버의 상주 메모리(RSS) 합계는 최대 약 15 GiB였습니다. 브라우저와 다른 앱의 메모리는 별도로 필요합니다. 전체 앱의 최소 사양은 아직 측정하지 않았습니다. [모델별 메모리와 측정 조건](benchmark/resources.md) |
| 브라우저와 오디오 장치 | 마이크 연습에는 브라우저 마이크 권한, 일본어 음성 재생에는 macOS Kyoko 음성이 필요합니다. 양방향 통역에는 한국어 마이크와 일본어 오디오를 공유하는 탭 또는 서로 다른 두 입력 장치를 사용합니다. 한쪽 언어만 시험할 때는 마이크 하나로 충분합니다. |

```sh
./yoyaku setup          # 처음 한 번 실행해 엔진과 기본 모델을 내려받고 파일을 검증합니다.
./yoyaku serve          # 앱을 실행합니다. 종료하려면 Ctrl-C를 누르세요.
```

- **문장별 연습**에서는 점원 문구를 듣고 마이크 또는 직접 입력으로 답합니다. [예약 연습 열기](http://127.0.0.1:3002/)
- **연속 통역**에서는 입력 장치와 언어 방향을 고르고 통역을 시작합니다.
  일본어 탭을 입력으로 쓸 때는 탭 선택 창에서 오디오 공유도 켜세요. [연속 통역 열기](http://127.0.0.1:3002/live)
- **전화 통역 + 로컬 LLM 모의 매장**에서는 매장 상황 프리셋이나 직접 적은 조건을 고르고 한국어 마이크로 대화합니다.
  전화 모듈이 마이크와 8 kHz 전화 음성을 글자로 바꾸거나 일본어 음성으로 합성하고, 로컬 LLM 모의 매장 직원이 지정한 상황에 맞춰 일본어 8 kHz 음성으로 답합니다. [전화 통역 열기](http://127.0.0.1:3002/phone)

## 전체 시스템 구조

`./yoyaku serve`는 웹 앱·전화 통역 브리지·음성 인식 서버·모델 관리자를 한 Go 프로세스에서 실행합니다.
모델 관리자는 별도 자식 프로세스로 LLM 하나를 띄웁니다.
서비스 간 연결은 이 Mac의 루프백 주소를 사용합니다.

```text
Browser (public/)                  Local Go Process (./yoyaku serve)
  |
  |-- /      (HTTP)      --> app.Server :3002
  |-- /live  (WebSocket) --> app.Server :3002 --call--> interpreter.Session
  +-- /phone (HTTP+SSE)  --> phonebridge.Server (mounted on :3002)
                               |-- LocalPhone (8 kHz PCMU)
                               |-- MockShopPeer / ReservationTracker
                               +-- Observe() --call--> interpreter.Session

app.Server / phonebridge.Server
  |-- worker.Client   --HTTP--> speech.Server :8092 (Cgo whisper.cpp)
  |-- worker.Client   --HTTP--> llama-server :8091  (GGUF child process)
  +-- SynthesizeWAV() --exec--> /usr/bin/say (macOS Kyoko)

model.Manager :8093 --process--> llama-server :8091 (start / stop / switch)
```

범례: `-->` 요청 또는 데이터 전달, `--call-->` 프로세스 내부 Go 호출, `--HTTP-->` 루프백 HTTP 요청, `--exec-->` 외부 명령 실행, `--process-->` 자식 프로세스 제어.

브라우저는 각 언어의 녹음을 16 kHz 모노 PCM16 WAV로 보냅니다.
Whisper는 말을 받아쓰고 인식한 토큰마다 녹음에서의 끝 시각을 표시합니다.
Go 제어기는 같은 구간을 다시 들었을 때 원문이 유지되는지 확인합니다.
언어 모델(LLM)은 지금까지 들은 말만으로 뜻이 통하는지 판단하고 한국어와 일본어를 서로 번역합니다.
모델 계산은 C++/Metal 엔진에서 실행하므로 앱을 실행할 때 Node.js나 Python을 설치할 필요는 없습니다.

```text
점원(A): 일본어 음성 --STT--> 원문 스트림 --> interpreter.Session (판단·번역) --> 한국어 자막
사용자(B): 한국어 음성 --STT--> 원문 스트림 --> interpreter.Session (판단·번역) --TTS--> 일본어 음성
```

범례: `--STT-->` 음성 인식(Whisper), `-->` 텍스트·이벤트 전달, `--TTS-->` 일본어 음성 합성(Kyoko).

가령 “취소하려고요”만 들었다면 번역할 수 있지만, “취소하려고요, 아, 그게 아니라…”까지 들었다면 정정 내용을 기다려야 합니다.
모델은 그 시점까지 들은 말로 뜻이 통하면 `R`, 더 들어야 하면 `W`를 돌려줍니다.

Go 제어기는 두 번 연속 같은 말로 인식되고 일정 시간 바뀌지 않은 앞부분을 찾습니다.
오프라인 스트림 테스트 기본값(`Options{}`)은 안정화 600 ms·후속 오디오 400 ms·무음 700 ms를 쓰고, 실시간 통화(`/live`, `/phone`)는 `LowLatencyOptions()`(전송 간격 350 ms·안정화 350 ms·후속 오디오 300 ms·무음 500 ms, 규칙 즉시 판단과 절 단위 스트리밍 TTS 포함)를 씁니다.
모델이 기한 안에 `R`을 돌려줘도, 세션이 열려 있고 현재 원문에서 같은 구간과 그 끝 시각을 확인할 수 있어야 확정합니다.
사용자가 재생 중단을 누르거나 일본어 송출 중 다시 말하기 시작하면(자동 끼어들기), 이전 출력 세대를 무효화하고 브라우저나 전화 회선의 재생을 취소합니다.

### 전화 모듈 · 번역 모듈 · 로컬 LLM 모의 매장 (`/phone`)

전화 통역(`/phone`)은 WebSocket이나 별도 포트 없이 한 Go 프로세스 안에서 전화 모듈과 번역 모듈을 인터페이스로 분리해 연결합니다.

```text
내 발화: 한국어 마이크 --HTTP--> phonebridge (STT) --Observe--> interpreter.Session --TTS/PCMU--> LocalPhone (mark)
매장 응답: MockShopPeer --PCMU--> LocalPhone --> phonebridge (STT) --Observe--> interpreter.Session --SSE--> 브라우저 자막
```

범례: `--HTTP-->` 마이크 WAV 업로드, `--Observe-->` 텍스트·단어 끝 시각 전달, `--TTS/PCMU-->` 일본어 음성 합성과 8 kHz PCMU 송출, `--PCMU-->` 8 kHz PCMU 주입, `--SSE-->` 실시간 자막·상태 스트림.

- 전화 모듈(`internal/phonebridge`)은 소리와 텍스트 사이의 변환을 전담합니다.
  내 한국어 마이크 녹음(16 kHz WAV)과 전화 회선에서 들어온 일본어 음성(8 kHz PCMU → 16 kHz 복원)을 `Transcriber`로 받아써 번역 모듈에 넘깁니다.
  번역 모듈이 확정한 일본어 문장만 `Synthesizer`로 합성해 8 kHz PCMU 프레임으로 회선(`PhoneSink`)에 보냅니다.
- 번역 모듈(`internal/interpreter`)은 오디오 형식을 알지 못한 채 `Translator.Observe`로 텍스트와 단어 끝 시각 스트림만 받아 번역 시점을 판단하고 번역합니다.
  말하는 도중 `"2명으로"` → `"2명으로 예약하려고"` → `"2명으로 예약하려고 하는데요."`처럼 누적 스트림이 들어와도 뜻이 완결돼 `R`을 받은 시점에 **한 번만** 확정합니다.
  확정한 구간은 곧바로 녹음에서 덜어내므로(`audio.consume`) 전화 회선에 같은 일본어가 중복 송출되지 않습니다.
- 로컬 LLM 모의 매장(`MockShopPeer`)은 실제 Twilio 회선이나 통화 상대가 없을 때 시험하기 위해 통역기 바깥에 둔 상대역입니다.
  내 일본어 음성의 마지막 절이 회선에서 재생 완료(`mark`)되면 전체 번역문을 모의 매장에 전달합니다.
  모의 매장은 미리 설정한 매장 상황에 맞춰 짧은 일본어 대사를 만들고 8 kHz PCMU로 회선에 흘려 보냅니다.
- 예약 메모 추적기(`ReservationTracker`)는 확정된 대화 이력을 모아 두었다가 LLM 대기열이 완전히 유휴일 때만 사용자 참고용 예약 요약 카드를 비동기로 갱신하며 예약을 대신 승인하지 않습니다.
- 통화 세션마다 `.artifacts/phone-sessions/<call_id>/`에 모듈 간 통신 로그(`module-comm.jsonl`)와 WAV 녹음이 자동으로 남으며, 비정상 종료로 남은 미완료 세션은 다음 서버 시작 시 `interrupted`로 정리합니다.
  화면 구성과 모의 매장 테스트 절차는 아래 전화 모의 환경 절에서 확인할 수 있습니다. [전화 모의 환경](#모델포트전화-모의-환경)
- **실시간 통역 세션은 `/live`와 `/phone`을 합쳐 한 번에 하나만 열 수 있습니다.**
  세션이 열려 있는 동안에는 다른 통역 시작, 문장 연습 음성 재생, UI 모델 전환을 막아 모델과 오디오 상태가 섞이지 않게 합니다.

## 예약 상황을 직접 테스트하기

브라우저, CLI, 오프라인 테스트는 아래 15개 대화를 같은 파일에서 읽습니다. [예약 대화 원본](testdata/reservations/scenarios.json)

| 분류 | 케이스 ID | 직접 확인할 부분 |
| --- | --- | --- |
| 기본 예약 | `normal-booking` | 날짜·인원·시간·이름·최종 접수 |
| 대체 시간 | `alternative-accepted`, `alternative-declined` | 제안·수락·거절과 실제 시간 |
| 만석·연락 | `fully-booked-callback` | 답변이 필요 없는 안내, 연락 동의, 번호 |
| 이름 | `name-repetition` | 이름 음차와 반복 요청 |
| 잘못된 날짜 | `wrong-date-readback` | 점원이 잘못 되짚은 날짜와 사용자가 바로잡은 날짜 |
| 인원 | `party-match`, `party-mismatch` | 확인 질문, 두 명/네 명과 정정 |
| 발화 흐름 | `stt-revision-pause`, `interrupt-and-ack` | 멈춤·짧은 맞장구·정정의 의미 보존 |
| 조건 | `fee-and-cancellation-terms`, `seat-and-allergy` | 가격·수수료·좌석·알레르기·부정 |
| 변경·취소 | `change-existing-booking`, `cancel-existing-booking` | 날짜 변경과 취소, 요청과 완료 상태 |
| 대기·전환 | `hold-and-transfer` | 대기 안내와 담당자의 반복 질문 |

1. 화면에서 케이스를 고르고 **연습 시작**을 누릅니다.
2. 점원의 일본어 음성을 듣고 한국어 자막을 확인합니다.
3. 내 차례에 **마이크로 답하기**를 누르고 자유롭게 한국어로 답합니다.
   직접 입력도 가능합니다.
4. 화면에 받아쓴 원문부터 확인합니다.
   “두 명”을 다르게 알아들었다면 같은 말을 직접 입력해 번역해 보세요.
   음성 인식에서 생긴 오류인지 번역에서 생긴 오류인지 구분할 수 있습니다.
5. 번역 아래의 **기대 의미/참고 번역**을 펼쳐 비교하고, 케이스별 확인 항목을 직접 체크합니다.
6. **다음 점원 문구**로 진행하고 **테스트 기록 저장**으로 JSON을 내려받습니다.

두 명을 네 명으로 고치는 연습부터 시작할 수 있습니다. [인원 정정 케이스 열기](http://127.0.0.1:3002/?scenario=party-mismatch)

저장한 JSON에는 연습한 상황과 차례, 실제 원문과 번역, 사용한 모델과 프롬프트 버전, 처리 시간, 음성 인식 정보, 직접 체크한 항목이 들어갑니다.
원본 녹음은 포함하지 않습니다.
기록을 보관하려면 다른 상황으로 바꾸거나 연습을 다시 시작하기 전에 내려받으세요.

연습할 때 점원의 대사는 정해진 순서로 나옵니다.
내가 다른 말로 답해도 앱은 실제 답변을 번역합니다.
참고 번역과 표현이 달라도 날짜나 인원처럼 내가 전하려던 내용이 맞는지 확인하세요.
연습 화면에서는 녹음을 마치면 번역이 나옵니다.
말하는 도중 자막이 어떻게 바뀌는지 보려면 연속 통역 화면을 여세요. [연속 통역 열기](http://127.0.0.1:3002/live)

```sh
./yoyaku scenarios list
./yoyaku scenarios show party-mismatch  # 대화 원문·참고 번역·확인 항목
./yoyaku scenarios json                # 전체 공통 케이스 JSON
```

## 번역 시점 판단 테스트

예를 들어 점원이 가게 이름을 한 음절씩 말하면 첫 음절부터 번역하기는 어렵습니다.
테스트에서는 원문이 조금씩 늘어날 때 제어기가 언제 모델에 판단을 요청하는지, 답을 받으면 원문을 어디까지 확정하는지를 따로 확인합니다.
구간을 고르는 코드는 `internal/interpreter/segment.go`, 규칙 즉시 판단은 `internal/interpreter/fast_judge.go`, 결과를 확인하고 확정하는 코드는 `internal/interpreter/session.go`, 판단에 쓰는 프롬프트는 `internal/worker/prompts.json`에 있습니다.

Go 제어기는 인식 원문과 끝 시각이 유지된 앞부분을 골라 규칙 또는 언어 모델에 `R`/`W`를 묻고, `R`을 받은 시점에 현재 원문과 정렬을 다시 확인한 뒤 그 구간만 확정하고 남은 오디오를 다음 판단으로 넘깁니다.

- 시간 순서대로 재생하는 사례 12개에는 한 음절씩 들어오는 인사, 짧은 맞장구, 만석 안내, 말을 멈춘 조건절, 인원 정정과 부정, 긴 무음, 뒤가 덜 들어온 문장이 있습니다.
  같은 녹음을 다시 인식해 원문이 바뀌거나 구간 끝을 판단할 근거가 부족한 경우도 다룹니다. [시간 순서별 사례](testdata/decision/streams.json)
- 기본 평가 문구 48개로는 언어 모델이 그 문구만 보고 뜻이 완결됐는지 판단하는 능력을 확인합니다.
  실험 간 비교를 위해 해석이 애매한 문구도 처음 붙인 라벨을 유지합니다. [기본 판단 문구](testdata/decision/readiness.json)

```sh
make test-decision                    # 모델 없이 타이밍·상태 전이 회귀 테스트
./yoyaku decision list
./yoyaku decision run ja-greeting      # 실제 활성 LLM, 선택한 스트림 하나만 재생
./yoyaku decision run ko-condition-pause
```

모델 없이 동작을 점검하려면 `make test-decision`을 실행하세요.
모의 모델이 정해진 R/W를 돌려주므로, 실패한 사례에서 판단을 잘못 요청했는지, 응답을 받은 뒤 잘못된 구간을 확정했는지 찾을 수 있습니다.

실제 모델의 답이 궁금하다면 `./yoyaku serve`를 실행해 둔 뒤 다른 터미널에서 `decision run`을 사용하세요.
이 명령은 준비해 둔 인식 원문을 실제 Go 제어기와 LLM에 차례로 보냅니다.
시계는 가상이므로 5초짜리 무음도 즉시 재생합니다.
마이크·음성 인식·번역·음성 합성은 이 검사에서 실행하지 않습니다.
화면과 `.artifacts/decision/`의 JSON에서 요청 당시 원문, R/W 응답, 소요 시간, 최종 확정 구간을 확인할 수 있습니다.

모델에 판단을 요청할 때는 그때까지 들은 말만 사용합니다.
기대 답, 이후 발화, 참고 번역, 수동 확인 항목은 모델에 보내지 않습니다.
원문의 앞부분만 확정하면 뒤에 남은 오디오는 다음 판단에 사용합니다.

## 프로젝트 구조

```text
  cmd/yoyaku/             Go 실행 진입점
  internal/
    app/                  HTTP·WebSocket·마이크 연습 API·단일 세션 상태·macOS TTS
    decision/             R/W 입력 계약·라벨 검증·스트림 케이스 로더
    interpreter/
      boundary_test.go        전송 계층·모의 매장·예약 요약 의존 금지 경계 검사
      decision_test.go        안정화·조건절·정정·타임스탬프 회귀
      decision_stream_test.go 공통 12개 스트림의 타이밍 재생
      fast_judge_test.go      추임새·짧은 고정 응대 규칙 즉시 판단
      captions_test.go        잠정 자막·원문 수정·늦은 결과 폐기
      playback_test.go        재생 순서, 중단한 음성의 폐기, 브라우저의 중단 확인
      stream_tts_test.go      절 단위 스트리밍 TTS와 자동 끼어들기 중단
      guard_test.go           숫자 불일치·음성 인식 오인식 경고
      scenarios_test.go       15개 A/B 대화의 원문 전달
      session_test.go         입력 제한, 세션 종료, 응답 시간 초과, 요청이 밀릴 때의 처리
    scenario/             예약 케이스 공통 로더·검증
    worker/               실제 모델 HTTP(일반·SSE)·우선순위 큐·유휴 완료·모의 매장 응답
    model/                설치·SHA 검증·런타임 롤백·모델 프로세스 소유권
    speech/               WAV·언어·무음·동시 요청 검증
    nativewhisper/        Cgo ABI와 whisper.cpp 연결
    pcm/                  16 kHz WAV 디코딩·8 kHz PCMU 코덱·전화 음질 열화(대역통과·배경 소음)
    phonebridge/          단일 노드 전화 모듈(STT·TTS·8 kHz PCMU·LocalPhone)·모의 매장·예약 메모·파일 로그/WAV 녹음·/phone HTTP/SSE
    cli/                  serve / scenarios / decision / replay-audio / measure-latency / benchmark 등
    research/             벤치마크 문서 링크와 로컬 실험 원본 점검
  testdata/
    reservations/         수동 연습·대화 테스트 공통 케이스
    decision/             기본 판단 문구 48개·머뭇거림 관측 34개·시간 순서 케이스 12개
    translation/          기본 번역 24개·조건과 화자 역할을 담은 예약 의도 20개
    audio/                check-live·measure-latency용 합성 음성 두 개
  benchmark/              로컬 LLM 실험 개요, 모델 비교, 판단·번역 사례
  public/                 브라우저 UI(/, /live, /phone, phone-history.js)·오디오 캡처·재생·Node 단위 테스트(audio_test.mjs)
  .artifacts/             새 디버그 결과·실측 리포트·임시 출력, Git 제외
```

예약 대화를 추가하는 방법은 개발 지침에서, 자막이나 재생 순서를 정하는 규칙은 통역 사양에서 확인할 수 있습니다. [개발 지침](AGENTS.md) · [통역 사양](SPEC.md)

## 검증과 로컬 LLM 벤치마크

```sh
make check               # go vet, Go race 테스트, JS 문법·단위 테스트, 벤치마크 링크 검증 일괄 실행
make test                # 전체 Go 테스트, race detector, 모델 설치 불필요
make check-js            # 브라우저 JS 문법 검사와 ContinuousAudioBuffer·SpeechQueue 단위 테스트
make test-decision       # 번역 시점 판단에 집중
make test-scenarios      # 예약 케이스 스키마와 A/B 대화 전달
make vet
./yoyaku verify          # 벤치마크 문서 링크 점검. 로컬 원본이 있으면 해시와 평가 기록도 검증
./yoyaku check           # 실제 활성 LLM의 작은 R/W·번역 점검
./yoyaku check-audio path.wav ko
./yoyaku check-live      # 합성 음성으로 실제 ASR·LLM·WS·TTS 연결 확인
./yoyaku replay-audio --phone --snr 12 path.wav ja  # 전화 음질(8 kHz PCMU·배경 소음)로 연속 스트리밍 재생
./yoyaku measure-latency --trials 5                 # 실행 중인 로컬 모델로 저지연·스트리밍 TTS·예약 요약 반복 실측
```

`check-live`를 실행하려면 앱을 켜 두고 사용 중인 연속 통역(`/live`)이나 전화 통역(`/phone`) 세션을 종료하세요.
합성 음성 두 개로 일본어 입력이 한국어 자막으로 나오고, 한국어 입력에서 일본어 음성이 생성되는지 점검합니다. [점검용 음성 안내](testdata/audio/README.md)
`replay-audio`는 로컬 WAV를 브라우저의 연속 통역처럼 조금씩 누적해 `/api/live`로 보냅니다.
`--phone` 옵션을 주면 300~3,400 Hz 대역통과, 8 kHz G.711 μ-law(PCMU) 왕복, 식당 배경 소음(`--snr`)을 적용한 뒤 `.artifacts/replay-audio/`에 원문 수정·판단·확정 지표를 기록합니다.

모델을 고를 때는 같은 예약 문구에서 어느 모델이 뒷말을 기다렸고 어떤 모델이 날짜나 인원을 잘못 옮겼는지 비교해 보세요.
모델별 메모리 사용량과 자막·음성 재생까지 걸린 시간도 기록했습니다. [로컬 LLM 실험 기록](benchmark/README.md)

```sh
./yoyaku benchmark             # 기본 문구 48개의 번역 시점 판단, 24문장 번역
./yoyaku benchmark disfluency  # 머뭇거림·정정이 있는 34개 시점 판단, 예약 문장 20개 번역
```

앱을 실행하고 모델을 선택한 뒤 위 명령을 직접 실행하면 결과가 `.artifacts/native-benchmark/`에 저장됩니다.
두 명령 모두 번역 전용 모델에서는 번역만 실행합니다.
머뭇거림 실험에서는 같은 사람의 말을 여러 시점에서 끊고, 각 시점까지 들린 원문을 모델에 보냅니다.
억양에 따라 판단이 달라지는 네 문구는 실험 전에 `?`로 표시하고 점수에서 뺍니다.
명령은 모델의 응답과 소요 시간을 기록합니다.
새 번역의 뜻을 평가할 때는 원문과 번역문을 읽고 어떤 사실이나 조건이 달라졌는지 적습니다. [번역 시점 판단 문구](testdata/decision/disfluency.json) · [예약 문장별 확인 항목](testdata/translation/reservation-intent.json)

## 모델·포트·전화 모의 환경

기본 번역 모델은 Gemma 4 26B-A4B Q4_0 GGUF이고, Whisper small이 음성을 받아씁니다.
한 번에 LLM 하나를 불러오며 기본 문맥 길이는 8,192토큰, 호스트 캐시는 128 MiB입니다.
가중치 외에도 GPU 연산, 모델의 문맥 캐시(KV), 브라우저가 쓸 메모리가 필요합니다.
`--fit-target 8192`는 모델을 불러올 때 남겨 두려는 여유 메모리의 목표값입니다.
앱이 실제로 사용한 메모리는 모델별 측정표에서 확인할 수 있습니다. [모델별 메모리](benchmark/resources.md) · [모델 버전·크기·해시](models.json) · [엔진 버전](native-runtimes.json)

```sh
./yoyaku models list
./yoyaku models setup gemmae4b
./yoyaku models switch gemmae4b  # 연속 통역·전화 통역을 종료한 뒤
./yoyaku models switch gemma26b
```

`./yoyaku models list`에서 설치·전환할 수 있는 전체 모델 ID를 확인하고, 처음 쓰는 모델은 `./yoyaku models setup 프로필ID`로 내려받으세요.
연속 통역(`/live`)과 전화 통역(`/phone`, 로컬 LLM 모의 매장 포함)에는 번역 시점 판단과 번역을 함께 지원하는 범용 모델(`gemma26b`, `gemma12b`, `gemmae4b`, `qwen9b`, `tinyayawater` 등)을 사용합니다.
설치된 모델은 문장 연습(`/`)과 전화 통역(`/phone`) 화면 상단에서도 바로 전환할 수 있습니다.
Tencent HY-MT1.5(`hymt18b`, `hymt7b`)와 TranslateGemma(`translate12b`)는 문장 연습에서 쓸 수 있는 번역 전용 모델입니다. [모델별 비교 결과](benchmark/models.md)

| 포트 | 역할 |
| --- | --- |
| 3002 | 예약 연습(`/`)·연속 통역(`/live`, WS)·전화 통역(`/phone`, HTTP/SSE) |
| 8091 | 네이티브 llama-server |
| 8092 | Go 음성 서버 + whisper.cpp |
| 8093 | Go 모델 관리자 |

실제 전화(Twilio) 없이 로컬 LLM 모의 매장 직원과 음성으로 예약 대화를 시험하려면 `./yoyaku serve`를 실행한 뒤 [전화 통역 화면](http://127.0.0.1:3002/phone)을 여세요.
기본 예약 가능, 19시 만석·20시 제안, 코스·취소 수수료·알레르기, 인원·날짜 되묻기 정정, 직접 입력 등 5가지 매장 상황을 골라 대화할 수 있습니다.
상단의 모델 선택란에서는 설치된 범용 모델을 통화 시작 전에 바로 전환할 수 있습니다.
메인 탭에는 양측의 원어와 번역이 나란히 표시됩니다.
상단 **테스트 모드**는 실제 Twilio/SIP 회선을 연결하기 전까지 ON으로 고정됩니다.
**디버깅** 스위치를 켜면 메인 대화 옆에 8개 모듈의 실시간 송수신 보드와 `.artifacts/phone-sessions/<call_id>/module-comm.jsonl` 통신 타임라인이 함께 열립니다.
**히스토리 (이력)** 탭에서는 지난 통화 세션의 전체 트랙 WAV(`session_user_mic.wav`, `session_phone_outbound.wav`, `session_phone_inbound.wav`)와 발화별 WAV 클립을 파형으로 보며 재생하거나 내려받을 수 있습니다.
같은 화면에서 저장된 대화 기록과 모듈 통신 파일 로그도 다시 확인할 수 있습니다.
하단의 수동 테스트 도구에서는 고정 점원 대사나 로컬 WAV 파일(일본어·한국어)을 8 kHz 회선이나 사용자 입력으로 직접 넣어 볼 수 있습니다.
일본어 음성을 보내는 도중에 **일본어 송출 중단** 버튼을 누르면 `clear` 신호와 출력 세대 무효화가 동작하는지 확인할 수 있습니다.
실제 가게 번호와 통화하려면 `internal/phonebridge`의 `PhoneSink`와 인바운드 수신 어댑터를 실제 Twilio Media Streams나 SIP/PBX 회선에 연결하는 작업이 추가로 필요합니다.

연속 통역을 시험할 때는 언어별 입력을 따로 연결하고 헤드폰을 사용하세요.
짧은 말은 처음에 잘못 받아썼다가 더 듣고 고칠 수 있습니다.
실제 마이크와 소음, 8 kHz 전화 음질에서의 인식 정확도는 따로 확인해야 합니다.
Whisper가 “두 명”을 정확히 들었는지는 받아쓴 원문에서, 그 말이 녹음의 어디서 끝났는지는 토큰의 시간 정보에서 확인할 수 있습니다.
Qwen3-ASR과 별도 정렬 모델을 검토한 이유는 음성 인식 모델 비교 문서에 정리했습니다. [음성 인식 모델과 정렬 방식 비교](docs/speech-model-comparison.md)
