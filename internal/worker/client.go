package worker

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"yoyaku/internal/decision"
	"yoyaku/internal/interpreter"
	"yoyaku/internal/model"
)

//go:embed prompts.json
var promptBytes []byte
var Prompts struct {
	ChunkVersion       string            `json:"chunk_version"`
	Chunk              string            `json:"chunk_prompt"`
	TranslationVersion string            `json:"translation_version"`
	NativeVersion      string            `json:"native_version"`
	Translations       map[string]string `json:"translations"`
	SummaryVersion     string            `json:"summary_version"`
	Summary            string            `json:"summary_prompt"`
}

func init() {
	if err := json.Unmarshal(promptBytes, &Prompts); err != nil {
		panic(err)
	}
}

type Profile = model.Profile
type Model struct {
	Profile         string `json:"profile"`
	TranslationOnly bool   `json:"translation_only"`
}

// ShopTurn은 테스트용 모의 매장 직원 역할극에서 로컬 LLM에 넘기는 대화 이력의 한 턴이다.
type ShopTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ReservationSummary는 확정된 대화에서 유휴 시점에만 추출하는 사용자 참고용 예약 정보 요약이다.
// 통역기 바깥에서 동작하며 예약을 대신 확정하지 않는다.
type ReservationSummary struct {
	Status             string  `json:"status"`
	Date               string  `json:"date"`
	Time               string  `json:"time"`
	PartySize          string  `json:"party_size"`
	Seating            string  `json:"seating"`
	Name               string  `json:"name"`
	Phone              string  `json:"phone"`
	Allergies          string  `json:"allergies"`
	CancellationPolicy string  `json:"cancellation_policy"`
	Notes              string  `json:"notes"`
	PromptVersion      string  `json:"prompt_version,omitempty"`
	LatencyMS          float64 `json:"latency_ms,omitempty"`
}
type Client struct {
	HTTP                          *http.Client
	LLMURL, SpeechURL, ControlURL string
	Profiles                      map[string]Profile
	llm, stt                      *queue
	key                           string
}

func New(ctx context.Context, root string) (*Client, error) {
	data, err := os.ReadFile(filepath.Join(root, "models.json"))
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Profiles map[string]Profile `json:"profiles"`
	}
	if err = json.Unmarshal(data, &catalog); err != nil {
		return nil, err
	}
	key, err := model.LocalKey(root)
	if err != nil {
		return nil, err
	}
	client := NewWithProfiles(ctx, catalog.Profiles)
	client.key = key
	return client, nil
}
func NewWithProfiles(ctx context.Context, profiles map[string]Profile) *Client {
	return &Client{HTTP: &http.Client{Timeout: 135 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, LLMURL: "http://127.0.0.1:8091", SpeechURL: "http://127.0.0.1:8092", ControlURL: "http://127.0.0.1:8093", Profiles: profiles, llm: newQueue(ctx, 8), stt: newQueue(ctx, 4)}
}
func marshal(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
func (c *Client) request(ctx context.Context, method, url string, body []byte, headers map[string]string, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if c.key != "" && strings.HasPrefix(url, c.LLMURL+"/") {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 2*1024*1024+1))
	if err != nil {
		return err
	}
	if len(data) > 2*1024*1024 {
		return errors.New("Oversized worker response")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("Local worker HTTP %d", response.StatusCode)
	}
	if result != nil {
		return json.Unmarshal(data, result)
	}
	return nil
}
func (c *Client) Model(ctx context.Context) (Model, error) {
	var data struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.request(ctx, "GET", c.LLMURL+"/v1/models", nil, nil, &data); err != nil {
		return Model{}, err
	}
	if len(data.Data) != 1 {
		return Model{}, errors.New("Run one registered local model")
	}
	for id, p := range c.Profiles {
		if strings.HasSuffix(data.Data[0].ID, "/"+p.Directory) {
			return Model{id, p.TranslationOnly}, nil
		}
	}
	return Model{}, errors.New("Unregistered local model")
}
func (c *Client) SpeechHealth(ctx context.Context) (map[string]any, error) {
	var result map[string]any
	err := c.request(ctx, "GET", c.SpeechURL+"/health", nil, nil, &result)
	return result, err
}
func (c *Client) Control(ctx context.Context, method, path string, body []byte) (json.RawMessage, error) {
	var result json.RawMessage
	err := c.request(ctx, method, c.ControlURL+path, body, map[string]string{"Content-Type": "application/json"}, &result)
	return result, err
}
func (c *Client) Transcribe(ctx context.Context, wav []byte, language string, timestamps bool) (interpreter.Recognition, error) {
	value, err := c.stt.do(ctx, func(ctx context.Context) (any, error) {
		var result interpreter.Recognition
		flag := "0"
		if timestamps {
			flag = "1"
		}
		err := c.request(ctx, "POST", c.SpeechURL+"/transcribe", wav, map[string]string{"Content-Type": "audio/wav", "X-Source-Language": language, "X-Word-Timestamps": flag}, &result)
		return result, err
	})
	if err != nil {
		return interpreter.Recognition{}, err
	}
	return value.(interpreter.Recognition), nil
}
func (c *Client) Judge(ctx context.Context, input interpreter.ChunkInput, expected string) (interpreter.Result, error) {
	if strings.TrimSpace(input.Text) == "" || utf8.RuneCountInString(input.Text) > 4000 {
		return interpreter.Result{}, errors.New("Invalid chunk source")
	}
	previous := []rune(input.Previous)
	if len(previous) > 1000 {
		input.Previous = string(previous[len(previous)-1000:])
	}
	return c.infer(ctx, input, Prompts.Chunk, 4, expected, true, Prompts.ChunkVersion, enqueueOptions{priority: priorityJudge})
}

func trimRecentTurns(turns []interpreter.Turn) []interpreter.Turn {
	if len(turns) == 0 {
		return nil
	}
	if len(turns) > 4 {
		turns = turns[len(turns)-4:]
	}
	out := make([]interpreter.Turn, 0, len(turns))
	for _, t := range turns {
		text := strings.TrimSpace(t.Text)
		if text == "" || (t.Speaker != "shop" && t.Speaker != "user") {
			continue
		}
		r := []rune(text)
		if len(r) > 300 {
			text = string(r[len(r)-300:])
		}
		out = append(out, interpreter.Turn{Speaker: t.Speaker, Text: text})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (c *Client) Translate(ctx context.Context, input interpreter.TranslationInput, expected string) (interpreter.Result, error) {
	prompt, ok := Prompts.Translations[input.Source+":"+input.Target]
	if !ok || strings.TrimSpace(input.Text) == "" || utf8.RuneCountInString(input.Text) > 8192 {
		return interpreter.Result{}, errors.New("Invalid translation source")
	}
	input.Recent = trimRecentTurns(input.Recent)
	opts := enqueueOptions{priority: priorityFinalCaption}
	if input.Provisional {
		opts = enqueueOptions{priority: priorityProvisional, skipIfHigherQueued: true}
	} else if input.Target == "ja-JP" {
		opts = enqueueOptions{priority: priorityUserCommit}
	}
	return c.infer(ctx, input, prompt, 512, expected, false, Prompts.TranslationVersion, opts)
}

// TranslateStream은 llama-server의 SSE 스트리밍(stream: true)으로 번역 토큰을 실시간 수신해 onDelta로 흘려보낸다.
// 서버가 일반 JSON으로 응답하는 테스트 환경이나 번역 전용 프로파일에서는 자동으로 단건 JSON 경로로 호환 동작한다.
func (c *Client) TranslateStream(ctx context.Context, input interpreter.TranslationInput, expected string, onDelta func(delta string)) (interpreter.Result, error) {
	prompt, ok := Prompts.Translations[input.Source+":"+input.Target]
	if !ok || strings.TrimSpace(input.Text) == "" || utf8.RuneCountInString(input.Text) > 8192 {
		return interpreter.Result{}, errors.New("Invalid translation source")
	}
	input.Recent = trimRecentTurns(input.Recent)
	opts := enqueueOptions{priority: priorityFinalCaption}
	if input.Provisional {
		opts = enqueueOptions{priority: priorityProvisional, skipIfHigherQueued: true}
	} else if input.Target == "ja-JP" {
		opts = enqueueOptions{priority: priorityUserCommit}
	}
	value, err := c.llm.doWith(ctx, opts, func(ctx context.Context) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		started := time.Now()
		model, err := c.Model(ctx)
		if err != nil {
			return nil, err
		}
		if expected != "" && model.Profile != expected {
			return nil, errors.New("Model changed; restart interpretation")
		}
		if model.TranslationOnly {
			return nil, errors.New("Selected model supports translation only")
		}
		payload, err := marshal(input)
		if err != nil {
			return nil, err
		}
		body := map[string]any{
			"model":                "default_model",
			"stream":               true,
			"temperature":          0,
			"seed":                 0,
			"max_tokens":           512,
			"chat_template_kwargs": map[string]bool{"enable_thinking": false},
			"messages": []map[string]string{
				{"role": "system", "content": prompt},
				{"role": "user", "content": string(payload)},
			},
		}
		data, err := marshal(body)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", c.LLMURL+"/v1/chat/completions", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream, application/json")
		if c.key != "" {
			req.Header.Set("Authorization", "Bearer "+c.key)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Local worker HTTP %d", resp.StatusCode)
		}

		var full strings.Builder
		finishReason := ""
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(ct, "text/event-stream") {
			scanner := bufio.NewScanner(io.LimitReader(resp.Body, 2*1024*1024))
			scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
			for scanner.Scan() {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				line := strings.TrimSpace(scanner.Text())
				if line == "" || strings.HasPrefix(line, ":") {
					continue
				}
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if raw == "" {
					continue
				}
				if raw == "[DONE]" {
					break
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
						Message struct {
							Content string `json:"content"`
						} `json:"message"`
						Finish string `json:"finish_reason"`
					} `json:"choices"`
				}
				if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
					return nil, err
				}
				if len(chunk.Choices) == 0 {
					continue
				}
				choice := chunk.Choices[0]
				if choice.Finish != "" {
					finishReason = choice.Finish
				}
				delta := choice.Delta.Content
				if delta == "" {
					delta = choice.Message.Content
				}
				if delta != "" {
					if full.Len()+len(delta) > 16000 {
						return nil, errors.New("Invalid or truncated model response")
					}
					full.WriteString(delta)
					if onDelta != nil && ctx.Err() == nil {
						onDelta(delta)
					}
				}
			}
			if err := scanner.Err(); err != nil {
				return nil, err
			}
		} else {
			// 일반 JSON 응답 서버(테스트 목 등)와의 호환 경로
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
			if err != nil {
				return nil, err
			}
			if len(raw) > 2*1024*1024 {
				return nil, errors.New("Oversized worker response")
			}
			var response struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
					Finish string `json:"finish_reason"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(raw, &response); err != nil {
				return nil, err
			}
			if len(response.Choices) != 1 {
				return nil, errors.New("Missing model response")
			}
			choice := response.Choices[0]
			finishReason = choice.Finish
			text := strings.TrimSpace(choice.Message.Content)
			if text != "" {
				full.WriteString(text)
				if onDelta != nil && ctx.Err() == nil {
					onDelta(text)
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text := strings.TrimSpace(full.String())
		if text == "" || len(text) > 16000 || finishReason == "length" {
			return nil, errors.New("Invalid or truncated model response")
		}
		after, err := c.Model(ctx)
		if err != nil || after.Profile != model.Profile {
			return nil, errors.New("Model changed during inference")
		}
		return interpreter.Result{
			Text:          text,
			PromptVersion: Prompts.TranslationVersion,
			LatencyMS:     float64(time.Since(started).Microseconds()) / 1000,
		}, nil
	})
	if err != nil {
		return interpreter.Result{}, err
	}
	return value.(interpreter.Result), nil
}

// ExtractReservationSummary는 확정된 대화 이력에서 날짜·시각·인원·좌석·성함·취소 규정·확정 언급 여부를
// 사용자 참고용 JSON으로 추출한다. 실시간 통역을 방해하지 않도록 추론 큐가 완전히 유휴일 때만 실행한다.
func (c *Client) ExtractReservationSummary(ctx context.Context, turns []interpreter.Turn, expected string) (ReservationSummary, error) {
	if len(turns) == 0 {
		return ReservationSummary{}, errors.New("Empty dialogue turns")
	}
	if len(turns) > 20 {
		turns = turns[len(turns)-20:]
	}
	clean := make([]interpreter.Turn, 0, len(turns))
	for _, t := range turns {
		text := strings.TrimSpace(t.Text)
		if text == "" || (t.Speaker != "shop" && t.Speaker != "user") {
			continue
		}
		r := []rune(text)
		if len(r) > 400 {
			text = string(r[:400])
		}
		clean = append(clean, interpreter.Turn{Speaker: t.Speaker, Text: text})
	}
	if len(clean) == 0 {
		return ReservationSummary{}, errors.New("Empty dialogue turns")
	}
	value, err := c.llm.doWith(ctx, enqueueOptions{priority: prioritySummary, onlyWhenIdle: true}, func(ctx context.Context) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		started := time.Now()
		model, err := c.Model(ctx)
		if err != nil {
			return nil, err
		}
		if expected != "" && model.Profile != expected {
			return nil, errors.New("Model changed during reservation summary")
		}
		if model.TranslationOnly {
			return nil, errors.New("Selected model supports translation only")
		}
		payload, err := marshal(map[string]any{"turns": clean})
		if err != nil {
			return nil, err
		}
		body := map[string]any{
			"model":                "default_model",
			"stream":               false,
			"temperature":          0,
			"seed":                 0,
			"max_tokens":           256,
			"chat_template_kwargs": map[string]bool{"enable_thinking": false},
			"messages": []map[string]string{
				{"role": "system", "content": Prompts.Summary},
				{"role": "user", "content": string(payload)},
			},
		}
		data, err := marshal(body)
		if err != nil {
			return nil, err
		}
		var response struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err = c.request(ctx, "POST", c.LLMURL+"/v1/chat/completions", data, map[string]string{"Content-Type": "application/json"}, &response); err != nil {
			return nil, err
		}
		if len(response.Choices) != 1 {
			return nil, errors.New("Missing reservation summary response")
		}
		summary, err := parseReservationSummary(response.Choices[0].Message.Content)
		if err != nil {
			return nil, err
		}
		after, err := c.Model(ctx)
		if err != nil || after.Profile != model.Profile {
			return nil, errors.New("Model changed during reservation summary")
		}
		summary.PromptVersion = Prompts.SummaryVersion
		summary.LatencyMS = float64(time.Since(started).Microseconds()) / 1000
		return summary, nil
	})
	if err != nil {
		return ReservationSummary{}, err
	}
	return value.(ReservationSummary), nil
}

func parseReservationSummary(raw string) (ReservationSummary, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ReservationSummary{}, errors.New("Invalid reservation summary JSON")
	}
	var out ReservationSummary
	if err := json.Unmarshal([]byte(s[start:end+1]), &out); err != nil {
		return ReservationSummary{}, err
	}
	switch strings.TrimSpace(out.Status) {
	case "unconfirmed", "requested", "waitlist", "confirmed_by_shop", "cancelled":
		out.Status = strings.TrimSpace(out.Status)
	default:
		out.Status = "unconfirmed"
	}
	trimField := func(v string) string {
		v = strings.TrimSpace(v)
		r := []rune(v)
		if len(r) > 120 {
			return string(r[:120])
		}
		return v
	}
	out.Date = trimField(out.Date)
	out.Time = trimField(out.Time)
	out.PartySize = trimField(out.PartySize)
	out.Seating = trimField(out.Seating)
	out.Name = trimField(out.Name)
	out.Phone = trimField(out.Phone)
	out.Allergies = trimField(out.Allergies)
	out.CancellationPolicy = trimField(out.CancellationPolicy)
	out.Notes = trimField(out.Notes)
	return out, nil
}

// ShopReply는 통역기 바깥의 모의 매장 직원 테스트에서만 호출한다.
// 활성 로컬 범용 LLM에 매장 상황 프롬프트와 지금까지의 일본어 대화를 넘겨 다음 매장 직원 대사를 생성한다.
func (c *Client) ShopReply(ctx context.Context, systemPrompt string, history []ShopTurn) (string, error) {
	if strings.TrimSpace(systemPrompt) == "" {
		return "", errors.New("Missing mock shop prompt")
	}
	value, err := c.llm.doWith(ctx, enqueueOptions{priority: priorityMockShop}, func(ctx context.Context) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		model, err := c.Model(ctx)
		if err != nil {
			return nil, err
		}
		if model.TranslationOnly {
			return nil, errors.New("Selected model supports translation only")
		}
		messages := make([]map[string]string, 0, len(history)+1)
		messages = append(messages, map[string]string{"role": "system", "content": systemPrompt})
		for _, turn := range history {
			if (turn.Role != "user" && turn.Role != "assistant") || strings.TrimSpace(turn.Content) == "" {
				continue
			}
			messages = append(messages, map[string]string{"role": turn.Role, "content": turn.Content})
		}
		body := map[string]any{
			"model":                "default_model",
			"stream":               false,
			"temperature":          0.3,
			"max_tokens":           160,
			"chat_template_kwargs": map[string]bool{"enable_thinking": false},
			"messages":             messages,
		}
		data, err := marshal(body)
		if err != nil {
			return nil, err
		}
		var response struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err = c.request(ctx, "POST", c.LLMURL+"/v1/chat/completions", data, map[string]string{"Content-Type": "application/json"}, &response); err != nil {
			return nil, err
		}
		if len(response.Choices) != 1 {
			return nil, errors.New("Missing mock shop response")
		}
		reply := strings.TrimSpace(response.Choices[0].Message.Content)
		if reply == "" || len(reply) > 4000 {
			return nil, errors.New("Invalid mock shop response")
		}
		after, err := c.Model(ctx)
		if err != nil || after.Profile != model.Profile {
			return nil, errors.New("Model changed during mock shop reply")
		}
		return reply, nil
	})
	if err != nil {
		return "", err
	}
	return value.(string), nil
}
func NativePrompt(text, source, target string) string {
	names := map[string][2]string{"ja-JP": {"Japanese", "ja"}, "ko-KR": {"Korean", "ko"}}
	from, to := names[source], names[target]
	return fmt.Sprintf("<start_of_turn>user\nYou are a professional %s (%s) to %s (%s) translator. Your goal is to accurately convey the meaning and nuances of the original %s text while adhering to %s grammar, vocabulary, and cultural sensitivities.\nProduce only the %s translation, without any additional explanations or commentary. Please translate the following %s text into %s:\n\n\n%s<end_of_turn>\n<start_of_turn>model\n", from[0], from[1], to[0], to[1], from[0], to[0], to[0], from[0], to[0], strings.TrimSpace(text))
}
func (c *Client) infer(ctx context.Context, input any, prompt string, maxTokens int, expected string, judge bool, version string, opts enqueueOptions) (interpreter.Result, error) {
	value, err := c.llm.doWith(ctx, opts, func(ctx context.Context) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		started := time.Now()
		model, err := c.Model(ctx)
		if err != nil {
			return nil, err
		}
		if expected != "" && model.Profile != expected {
			return nil, errors.New("Model changed; restart interpretation")
		}
		if judge && model.TranslationOnly {
			return nil, errors.New("Selected model supports translation only")
		}
		body := map[string]any{"model": "default_model", "stream": false, "temperature": 0, "seed": 0, "max_tokens": maxTokens, "chat_template_kwargs": map[string]bool{"enable_thinking": false}}
		path := "/v1/chat/completions"
		switch {
		case c.Profiles[model.Profile].TranslationTemplate == "hy-mt1.5":
			translation := input.(interpreter.TranslationInput)
			target := map[string]string{"ja-JP": "Japanese", "ko-KR": "Korean"}[translation.Target]
			content := fmt.Sprintf("Translate the following segment into %s, without additional explanation.\n\n%s", target, translation.Text)
			body["messages"] = []map[string]string{{"role": "user", "content": content}}
			version = "hy-mt1.5-non-zh-v1"
		case model.TranslationOnly:
			translation := input.(interpreter.TranslationInput)
			body["prompt"] = NativePrompt(translation.Text, translation.Source, translation.Target)
			version = Prompts.NativeVersion
			body["stop"] = []string{"<end_of_turn>"}
			path = "/v1/completions"
		default:
			data, err := marshal(input)
			if err != nil {
				return nil, err
			}
			body["messages"] = []map[string]string{{"role": "system", "content": prompt}, {"role": "user", "content": string(data)}}
		}
		data, err := marshal(body)
		if err != nil {
			return nil, err
		}
		var response struct {
			Choices []struct {
				Text    string `json:"text"`
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
				Finish string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err = c.request(ctx, "POST", c.LLMURL+path, data, map[string]string{"Content-Type": "application/json"}, &response); err != nil {
			return nil, err
		}
		if len(response.Choices) != 1 {
			return nil, errors.New("Missing model response")
		}
		choice := response.Choices[0]
		text := choice.Message.Content
		if path == "/v1/completions" {
			text = choice.Text
		}
		text = strings.TrimSpace(text)
		if judge {
			if _, err := decision.ParseLabel(text); err != nil {
				return nil, err
			}
		}
		if text == "" || len(text) > 16000 || (!judge && choice.Finish == "length") || (judge && text != "R" && text != "W") {
			return nil, errors.New("Invalid or truncated model response")
		}
		after, err := c.Model(ctx)
		if err != nil || after.Profile != model.Profile {
			return nil, errors.New("Model changed during inference")
		}
		return interpreter.Result{Text: text, PromptVersion: version, LatencyMS: float64(time.Since(started).Microseconds()) / 1000}, nil
	})
	if err != nil {
		return interpreter.Result{}, err
	}
	return value.(interpreter.Result), nil
}
