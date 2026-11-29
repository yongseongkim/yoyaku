package nativewhisper

import "testing"

func TestAssembleSegmentWordsPreservesLeadingUntimedToken(t *testing.T) {
	// 세그먼트 첫 토큰의 끝 시각이 0이어도 글자를 버리지 않고 다음 유효 토큰 앞에 붙여 보존해야 한다.
	words := assembleSegmentWords("ああ、はい。", 0, 1.2, 2.0, []tokenPiece{
		{text: "あ", t0: 0, t1: 0},
		{text: "あ、", t0: 10, t1: 45},
		{text: "はい", t0: 50, t1: 110},
		{text: "。", t0: 110, t1: 0},
	})
	if len(words) != 2 {
		t.Fatalf("got %d words: %#v", len(words), words)
	}
	if words[0].Word != "ああ、" || words[0].Start != 0 || words[0].End != 0.45 {
		t.Fatalf("unexpected first word: %#v", words[0])
	}
	if words[1].Word != "はい。" || words[1].End != 1.1 {
		t.Fatalf("unexpected second word: %#v", words[1])
	}
}

func TestAssembleSegmentWordsJoinsSplitUTF8AndClampsAudioEnd(t *testing.T) {
	raw := []byte("두 명")
	words := assembleSegmentWords("두 명", 0, 1.5, 1.0, []tokenPiece{
		{text: string(raw[:1]), t0: 5, t1: 20},
		{text: string(raw[1:3]), t0: 20, t1: 40},
		{text: string(raw[3:]), t0: 45, t1: 150},
	})
	if len(words) != 2 {
		t.Fatalf("got %d words: %#v", len(words), words)
	}
	if words[0].Word != "두" || words[0].Start != 0.05 || words[0].End != 0.4 {
		t.Fatalf("split UTF-8 failed: %#v", words[0])
	}
	if words[1].Word != " 명" || words[1].End != 1.0 {
		t.Fatalf("end time not clamped: %#v", words[1])
	}
}

func TestAssembleSegmentWordsFallbackWhenAllTokensUntimed(t *testing.T) {
	words := assembleSegmentWords("네 명입니다.", 0.1, 1.4, 2.0, []tokenPiece{
		{text: "네 명", t0: 0, t1: 0},
		{text: "입니다.", t0: 0, t1: 0},
	})
	if len(words) != 1 || words[0].Word != "네 명입니다." || words[0].Start != 0.1 || words[0].End != 1.4 {
		t.Fatalf("unexpected fallback: %#v", words)
	}
}
