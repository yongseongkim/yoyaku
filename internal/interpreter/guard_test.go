package interpreter

import (
	"context"
	"testing"
)

func TestCheckTranslationNumbersNoFalsePositivesAndCatchesMismatches(t *testing.T) {
	validPairs := [][2]string{
		{"두 명입니다.", "2名です。"},
		{"두 명이 아니라 네 명입니다.", "2名ではなく4名です。"},
		{"일곱 시 반에 예약하고 싶어요.", "7時半に予約したいのですが。"},
		{"오후 7시 반으로 부탁합니다.", "19時30分でお願いします。"},
		{"19時でしたらお席をご用意できます。", "저녁 7시라면 자리를 준비해 드릴 수 있습니다."},
		{"세 명 중 한 명만 못 가면 취소 수수료는 그 한 명 몫에만 붙나요?", "3人中1人だけ行けない場合、キャンセル料はその1人分だけかかりますか。"},
		{"席料はお一人五百円ですが、小学生以下のお子様からはいただきません。", "좌석료는 1인당 500엔이지만 초등학생 이하 어린이는 받지 않습니다."},
		{"席料はお一人五百円です。", "좌석료는 인당 500엔입니다."},
		{"領収書だけでしたら二枚に分けられます。", "영수증만이라면 두 장으로 나눠 드릴 수 있습니다."},
		{"뒤 네 자리가 0350인 번호로는 연락하지 말아 주세요.", "下4桁が0350の番号には連絡しないでください。"},
		{"14일이 아니라 24일입니다.", "14日ではなく24日です。"},
		{"한 번 확인해 볼게요.", "確認してみます。"},
	}
	for _, pair := range validPairs {
		if ws := CheckTranslationNumbers(pair[0], pair[1]); len(ws) != 0 {
			t.Errorf("unexpected number warning for valid pair (%q -> %q): %+v", pair[0], pair[1], ws)
		}
	}

	mismatchPairs := [][2]string{
		{"14일이 아니라 24일입니다.", "24日ではなく24日です。"},
		{"어른 2명, 아이 1명입니다.", "大人2名です。"},
		{"7시 반으로 예약할게요.", "7時で予約します。"},
		{"뒤 네 자리가 0350입니다.", "下4桁が0359です。"},
	}
	for _, pair := range mismatchPairs {
		ws := CheckTranslationNumbers(pair[0], pair[1])
		if len(ws) == 0 || ws[0].Code != "number_mismatch" {
			t.Errorf("expected number_mismatch for (%q -> %q), got %+v", pair[0], pair[1], ws)
		}
	}
}

func TestCheckASRSuspicionDetectsKnownMishearingsWithoutFalsePositives(t *testing.T) {
	suspects := []struct {
		track, text, code string
	}{
		{"user", "어린 2명입니다.", "asr_suspicious"},
		{"user", "임시 약이 아닙니다.", "asr_suspicious"},
		{"shop", "仮余薬ではありません。", "asr_suspicious"},
		{"shop", "本日は満石です。", "asr_suspicious"},
		{"shop", "キャンセル量がかかります。", "asr_suspicious"},
		{"shop", "予約予約予約予約です。", "asr_repetition"},
	}
	for _, tc := range suspects {
		ws := CheckASRSuspicion(tc.track, tc.text)
		if len(ws) == 0 || ws[0].Code != tc.code {
			t.Errorf("expected %s for (%s, %q), got %+v", tc.code, tc.track, tc.text, ws)
		}
	}

	clean := []struct{ track, text string }{
		{"user", "어른 두 명입니다."},
		{"user", "어린이 두 명입니다."},
		{"shop", "仮予約ではありません。"},
		{"shop", "本日は満席です。"},
		{"shop", "はい、はい、承知しました。"},
	}
	for _, tc := range clean {
		if ws := CheckASRSuspicion(tc.track, tc.text); len(ws) != 0 {
			t.Errorf("unexpected ASR warning for (%s, %q): %+v", tc.track, tc.text, ws)
		}
	}
}

func TestSessionAttachesGuardWarningsToEvents(t *testing.T) {
	h := setup(t, &fakeBackend{
		translate: func(_ context.Context, in TranslationInput, _ string) (Result, error) {
			if in.Source == "ko-KR" {
				return Result{Text: "24日ではなく24日です。"}, nil
			}
			return Result{Text: "임시 약이 아닙니다."}, nil
		},
	})
	h.audio("user", "14일이 아니라 24일입니다.", 1, 1)
	h.at.Add(700)
	h.audio("user", "14일이 아니라 24일입니다.", 2, 1)
	tts := h.next("tts.request", nil)
	ws, ok := tts["warnings"].([]Warning)
	if !ok || len(ws) == 0 || ws[0].Code != "number_mismatch" {
		t.Fatalf("expected number_mismatch warning on tts.request, got %#v", tts["warnings"])
	}

	seenBefore := len(h.seen)
	h.audio("shop", "仮余薬ではありません。", 1, 1)
	var trEv Event
	for _, e := range h.seen[seenBefore:] {
		if e["type"] == "transcript" && e["track"] == "shop" {
			trEv = e
		}
	}
	if trEv == nil {
		t.Fatalf("missing shop transcript in %#v", h.seen[seenBefore:])
	}
	tws, ok := trEv["warnings"].([]Warning)
	if !ok || len(tws) == 0 || tws[0].Code != "asr_suspicious" {
		t.Fatalf("expected asr_suspicious warning on shop transcript, got %#v", trEv["warnings"])
	}
	capEv := h.next("caption.update", func(e Event) bool { return e["segment_id"] == "shop-1" })
	cws, ok := capEv["warnings"].([]Warning)
	if !ok || len(cws) == 0 || cws[0].Code != "asr_suspicious" {
		t.Fatalf("expected asr_suspicious warning on shop caption.update, got %#v", capEv["warnings"])
	}
}
