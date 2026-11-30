package interpreter

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	// 예약 대화에서 자주 오인식되는 음성 인식 패턴(원문은 절대 임의 수정하지 않고 경고만 붙인다).
	reASRKoreanChild = regexp.MustCompile(`어린\s*(?:\d+|한|두|세|네|다섯|여섯)\s*(?:명|분)`)
	reASRTempDrug    = regexp.MustCompile(`(?:임시\s*약|가예\s*약|예약\s*약)`)
	reASRJaKariYaku  = regexp.MustCompile(`(?:仮余薬|仮与薬|余薬|予約薬)`)
	reASRJaManseki   = regexp.MustCompile(`(?:満石|万席|万石)`)
	reASRJaCancelQty = regexp.MustCompile(`キャンセル量`)

	// 숫자 추출용 정규식
	reArabicNum = regexp.MustCompile(`\d+(?:,\d{3})*`)
	reKoNative  = regexp.MustCompile(`(?:^|[^가-힣])(열두|열한|스무|열|아홉|여덟|일곱|여섯|다섯|네|세|두|한)\s*(명|분|시|개|자리|테이블|장|잔|시간|살|대)`)
	reKoSino    = regexp.MustCompile(`(?:^|[^가-힣])([일이삼사오육칠팔구십백천만]{1,6})\s*(일|월|명|분|시|원|엔|시간|세|살|대|층|장|인)`)
	reJaKanji   = regexp.MustCompile(`(お?[一二三四五六七八九十百千万]{1,6})\s*(名|人|時|日|月|分|円|歳|台|枚|時間|席|階)`)
	reHalfHour  = regexp.MustCompile(`(?:시\s*반|時半)`)
)

type extractedNumbers struct {
	ordered []string
	values  map[int]bool
	raws    map[string]bool
	hasHalf bool
	hasOne  bool
}

func normalizeFullWidthDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '０' && r <= '９' {
			b.WriteRune('0' + (r - '０'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var koNativeValues = map[string]int{
	"한": 1, "두": 2, "세": 3, "네": 4, "다섯": 5, "여섯": 6,
	"일곱": 7, "여덟": 8, "아홉": 9, "열": 10, "열한": 11, "열두": 12, "스무": 20,
}

func parseKoSino(s string) (int, bool) {
	digits := map[rune]int{'일': 1, '이': 2, '삼': 3, '사': 4, '오': 5, '육': 6, '칠': 7, '팔': 8, '구': 9}
	units := map[rune]int{'십': 10, '백': 100, '천': 1000, '만': 10000}
	return parseEastAsianInt(s, digits, units)
}

func parseJaKanji(s string) (int, bool) {
	s = strings.TrimPrefix(s, "お")
	digits := map[rune]int{'一': 1, '二': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	units := map[rune]int{'十': 10, '百': 100, '千': 1000, '万': 10000}
	return parseEastAsianInt(s, digits, units)
}

func parseEastAsianInt(s string, digits, units map[rune]int) (int, bool) {
	if s == "" {
		return 0, false
	}
	total := 0
	current := 0
	seen := false
	for _, r := range s {
		if d, ok := digits[r]; ok {
			if current > 0 {
				return 0, false
			}
			current = d
			seen = true
			continue
		}
		if u, ok := units[r]; ok {
			seen = true
			if u == 10000 {
				part := total + current
				if part == 0 {
					part = 1
				}
				total = part * 10000
				current = 0
			} else {
				mul := current
				if mul == 0 {
					mul = 1
				}
				total += mul * u
				current = 0
			}
			continue
		}
		return 0, false
	}
	if !seen {
		return 0, false
	}
	return total + current, true
}

func extractNumbers(text string) extractedNumbers {
	norm := normalizeFullWidthDigits(text)
	res := extractedNumbers{
		values: map[int]bool{},
		raws:   map[string]bool{},
	}
	seenOrder := map[string]bool{}
	add := func(label string, val int, leadingZero bool) {
		res.values[val] = true
		if leadingZero {
			res.raws[label] = true
		}
		if !seenOrder[label] {
			seenOrder[label] = true
			res.ordered = append(res.ordered, label)
		}
	}

	for _, match := range reArabicNum.FindAllString(norm, -1) {
		compact := strings.ReplaceAll(match, ",", "")
		val, err := strconv.Atoi(compact)
		if err != nil {
			continue
		}
		leadingZero := len(compact) > 1 && compact[0] == '0'
		add(compact, val, leadingZero)
	}
	for _, m := range reKoNative.FindAllStringSubmatch(norm, -1) {
		if val, ok := koNativeValues[m[1]]; ok {
			add(strconv.Itoa(val), val, false)
		}
	}
	for _, m := range reKoSino.FindAllStringSubmatch(norm, -1) {
		// "일요일"처럼 요일·명사 일부인 경우는 제외한다.
		if m[1] == "일" && m[2] == "일" {
			continue
		}
		if val, ok := parseKoSino(m[1]); ok {
			add(strconv.Itoa(val), val, false)
		}
	}
	for _, m := range reJaKanji.FindAllStringSubmatch(norm, -1) {
		if val, ok := parseJaKanji(m[1]); ok {
			add(strconv.Itoa(val), val, false)
		}
	}
	if reHalfHour.MatchString(norm) {
		res.hasHalf = true
	}
	if strings.Contains(norm, "혼자") || strings.Contains(norm, "1인") || strings.Contains(norm, "인당") || strings.Contains(norm, "お一人") || strings.Contains(norm, "一人") {
		res.hasOne = true
	}
	return res
}

// CheckTranslationNumbers는 원문에 있던 인원·날짜·시각·금액·전화번호 숫자가 번역문에서 누락되거나
// 엉뚱하게 바뀌었는지 결정론적으로 점검한다. 12시간/24시간 표기와 '반/半 ↔ 30'은 동치로 허용한다.
func CheckTranslationNumbers(source, translated string) []Warning {
	src := extractNumbers(source)
	if len(src.ordered) == 0 && !src.hasHalf {
		return nil
	}
	dst := extractNumbers(translated)
	normDst := normalizeFullWidthDigits(translated)

	satisfied := func(label string) bool {
		if len(label) > 1 && label[0] == '0' {
			return strings.Contains(normDst, label)
		}
		val, err := strconv.Atoi(label)
		if err != nil {
			return true
		}
		if dst.values[val] {
			return true
		}
		if val == 1 && dst.hasOne {
			return true
		}
		if val == 30 && dst.hasHalf {
			return true
		}
		if val >= 1 && val <= 12 && dst.values[val+12] {
			return true
		}
		if val >= 13 && val <= 23 && dst.values[val-12] {
			return true
		}
		return false
	}

	var missing []string
	for _, label := range src.ordered {
		if !satisfied(label) {
			missing = append(missing, label)
		}
	}
	if src.hasHalf && !dst.hasHalf && !dst.values[30] {
		missing = append(missing, "반(30분)")
	}
	if len(missing) == 0 {
		return nil
	}
	return []Warning{{
		Code:     "number_mismatch",
		Severity: "warn",
		Message:  fmt.Sprintf("원문의 숫자(%s)가 번역에서 빠지거나 바뀌었을 수 있습니다. 원문을 확인해 주세요.", strings.Join(missing, ", ")),
	}}
}

func hasRepetitionLoop(text string) bool {
	// 공백·구두점을 제거한 연속 문자열에서 2글자 이상 구절이 4회 이상 연달아 반복되면 Whisper 환각으로 의심한다.
	var compact []rune
	for _, r := range text {
		if unicode.IsSpace(r) || strings.ContainsRune(".,!?。、！？…", r) {
			continue
		}
		compact = append(compact, r)
	}
	n := len(compact)
	if n < 8 {
		return false
	}
	maxUnit := n / 4
	if maxUnit > 16 {
		maxUnit = 16
	}
	for unit := 2; unit <= maxUnit; unit++ {
		for start := 0; start+unit*4 <= n; start++ {
			chunk := string(compact[start : start+unit])
			reps := 1
			for pos := start + unit; pos+unit <= n; pos += unit {
				if string(compact[pos:pos+unit]) != chunk {
					break
				}
				reps++
				if reps >= 4 {
					return true
				}
			}
		}
	}
	return false
}

// CheckASRSuspicion은 예약 통화에서 자주 발생하는 음성 인식 오인식·반복 환각을 원문 수정 없이 경고한다.
func CheckASRSuspicion(track, text string) []Warning {
	var warnings []Warning
	if track == "user" {
		if reASRKoreanChild.MatchString(text) {
			warnings = append(warnings, Warning{
				Code:     "asr_suspicious",
				Severity: "warn",
				Message:  "원문에 '어린'이 인식되었습니다('어른' 오인식 가능). 맞는지 확인해 주세요.",
			})
		}
		if reASRTempDrug.MatchString(text) {
			warnings = append(warnings, Warning{
				Code:     "asr_suspicious",
				Severity: "warn",
				Message:  "원문에 예약과 어색한 단어('약')가 인식되었습니다. 원문을 확인해 주세요.",
			})
		}
	} else if track == "shop" {
		if reASRJaKariYaku.MatchString(text) {
			warnings = append(warnings, Warning{
				Code:     "asr_suspicious",
				Severity: "warn",
				Message:  "일본어 인식에 '仮余薬' 등 오인식 의심 단어가 있습니다('仮予約' 가능). 원문을 확인해 주세요.",
			})
		}
		if reASRJaManseki.MatchString(text) {
			warnings = append(warnings, Warning{
				Code:     "asr_suspicious",
				Severity: "warn",
				Message:  "일본어 인식에 '満石/万席' 오인식 의심 단어가 있습니다('満席' 가능). 원문을 확인해 주세요.",
			})
		}
		if reASRJaCancelQty.MatchString(text) {
			warnings = append(warnings, Warning{
				Code:     "asr_suspicious",
				Severity: "warn",
				Message:  "일본어 인식에 'キャンセル量'이 들어갔습니다('キャンセル料' 가능). 원문을 확인해 주세요.",
			})
		}
	}
	if hasRepetitionLoop(text) {
		warnings = append(warnings, Warning{
			Code:     "asr_repetition",
			Severity: "warn",
			Message:  "음성 인식에서 같은 구절이 반복되었습니다(환각 의심). 원문을 확인해 주세요.",
		})
	}
	return warnings
}

func mergeWarnings(groups ...[]Warning) []Warning {
	var out []Warning
	seen := map[string]bool{}
	for _, g := range groups {
		for _, w := range g {
			key := w.Code + ":" + w.Message
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, w)
		}
	}
	return out
}
