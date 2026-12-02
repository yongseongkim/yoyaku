package interpreter

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

func stopCaptionTimers(c *caption) {
	if c.debounce != nil {
		c.debounce.Stop()
		c.debounce = nil
	}
	if c.maxWait != nil {
		c.maxWait.Stop()
		c.maxWait = nil
	}
}
func (s *Session) updateCaption(id, text string, revision int, committed bool, recent []Turn) {
	c := s.captions[id]
	if c == nil {
		// 수정 중인 자막과 번역 중인 자막은 보존한다.
		// 공간이 필요하면 원문이 확정되고 진행 중인 번역이 없는 자막 중 가장 오래된 것을 지운다.
		for len(s.captionOrder) >= 64 {
			removed := false
			for i, oldID := range s.captionOrder {
				old := s.captions[oldID]
				if old.committed && old.job == nil {
					stopCaptionTimers(old)
					delete(s.captions, oldID)
					s.captionOrder = append(s.captionOrder[:i], s.captionOrder[i+1:]...)
					removed = true
					break
				}
			}
			if !removed {
				s.recovery("shop", "caption_capacity", "자막 처리가 밀리고 있습니다. 통역을 다시 시작해 주세요.")
				return
			}
		}
		c = &caption{id: id, order: s.captionCount}
		s.captionCount++
		s.captions[id] = c
		s.captionOrder = append(s.captionOrder, id)
	}
	changed := revision > c.revision
	if changed && c.lastRevision > 0 && !strings.HasPrefix(text, c.text) {
		s.emit(Event{"type": "caption.invalidate", "track": "shop", "segment_id": id, "previous_source_revision": c.lastRevision, "current_revision": revision, "reason": "source_replaced"})
	}
	c.text = text
	c.revision = revision
	c.committed = committed
	if committed {
		c.recent = recent
	}
	if c.job != nil && !strings.HasPrefix(text, c.job.text) {
		c.job.cancel()
		c.job = nil
	}
	if committed {
		c.deferred = false
		stopCaptionTimers(c)
		if c.lastRevision == revision && c.lastText != "" {
			s.caption(c, revision, c.lastText, false, mergeWarnings(CheckASRSuspicion("shop", c.text), CheckTranslationNumbers(c.text, c.lastText)))
		} else {
			s.startCaption(c)
		}
		return
	}
	if !changed {
		return
	}
	if c.debounce != nil {
		c.debounce.Stop()
	}
	c.debounce = time.AfterFunc(s.opts.CaptionDebounce, func() { s.mu.Lock(); defer s.mu.Unlock(); s.startCaption(c) })
	if c.maxWait == nil {
		c.maxWait = time.AfterFunc(s.opts.CaptionMaxWait, func() { s.mu.Lock(); defer s.mu.Unlock(); s.startCaption(c) })
	}
}
func (s *Session) caption(c *caption, revision int, text string, provisional bool, warnings []Warning) {
	ev := Event{"type": "caption.update", "track": "shop", "segment_id": c.id, "source_revision": revision, "current_revision": c.revision, "text": text, "provisional": provisional, "source_sequence": c.order}
	if len(warnings) > 0 {
		ev["warnings"] = warnings
	}
	s.emit(ev)
}
func (s *Session) startCaption(c *caption) {
	stopCaptionTimers(c)
	if s.closed || s.captions[c.id] != c || c.job != nil || c.lastRevision == c.revision {
		return
	}
	// 사용자가 확정한 한국어 발화를 번역 중이면 잠정 자막이 단일 슬롯 큐에서 경합하지 않도록 잠시 미룬다.
	if !c.committed && (s.userJob != nil || len(s.userQueue) > 0) {
		c.deferred = true
		return
	}
	c.deferred = false
	recent := c.recent
	if !c.committed {
		recent = s.recentTurnsLocked()
	}
	provisional := !c.committed
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.Deadline)
	job := &translationJob{text: c.text, revision: c.revision, cancel: cancel}
	c.job = job
	go func() {
		result, err := s.backend.Translate(ctx, TranslationInput{
			Text:        job.text,
			Source:      "ja-JP",
			Target:      "ko-KR",
			Recent:      recent,
			Provisional: provisional,
		}, s.model)
		s.mu.Lock()
		defer s.mu.Unlock()
		defer cancel()
		if s.closed || c.job != job {
			return
		}
		c.job = nil
		if errors.Is(err, ErrDeferred) && !c.committed {
			c.deferred = true
			return
		}
		if err != nil || ctx.Err() != nil || !validText(result.Text) {
			s.recovery("shop", "translation_error", "한국어 자막 번역에 실패했습니다. 다음 원문 갱신 때 다시 처리합니다.")
			return
		}
		if !strings.HasPrefix(c.text, job.text) {
			return
		}
		c.lastText = result.Text
		c.lastRevision = job.revision
		warnings := mergeWarnings(CheckASRSuspicion("shop", job.text), CheckTranslationNumbers(job.text, result.Text))
		s.caption(c, job.revision, result.Text, !c.committed || c.revision != job.revision, warnings)
		if c.revision > job.revision {
			s.startCaption(c)
		}
	}()
}
func (s *Session) resumeDeferredCaptionsLocked() {
	if s.closed || s.userJob != nil || len(s.userQueue) > 0 {
		return
	}
	for _, id := range s.captionOrder {
		c := s.captions[id]
		if c != nil && c.deferred && c.job == nil && c.lastRevision != c.revision {
			s.startCaption(c)
		}
	}
}
func validText(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 8192
}
func (s *Session) emitUserTTSLocked(item outgoing, job *translationJob, chunkIndex int, chunkText, fullText string, finalChunk bool, warnings []Warning) bool {
	if s.closed || s.userJob != job || s.generation != job.generation {
		return false
	}
	s.outputSequence++
	e := Event{
		"type":            "tts.request",
		"track":           "user",
		"segment_id":      item.id,
		"source_revision": 1,
		"source_text":     item.text,
		"text":            chunkText,
		"full_text":       fullText,
		"chunk_index":     chunkIndex,
		"final_chunk":     finalChunk,
		"language":        "ja-JP",
		"generation":      job.generation,
		"sequence":        s.outputSequence,
	}
	if len(warnings) > 0 {
		e["warnings"] = warnings
	}
	if s.clearID != "" {
		if len(s.held) >= 16 {
			s.emit(Event{"type": "error", "message": "음성 중단 확인이 없어 통역을 종료합니다."})
			s.closeLocked()
			return false
		}
		s.held = append(s.held, e)
	} else {
		s.emit(e)
	}
	return true
}

func (s *Session) drainUser() {
	if s.closed || s.userJob != nil || s.userBlocked || len(s.userQueue) == 0 {
		s.resumeDeferredCaptionsLocked()
		return
	}
	item := s.userQueue[0]
	s.userQueue = s.userQueue[1:]
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.Deadline)
	job := &translationJob{text: item.text, generation: item.generation, revision: 1, cancel: cancel}
	s.userJob = job
	input := TranslationInput{
		Text:   job.text,
		Source: "ko-KR",
		Target: "ja-JP",
		Recent: item.recent,
	}
	streamBackend, canStream := s.backend.(StreamingBackend)
	useStream := s.opts.StreamTTS && canStream
	go func() {
		defer cancel()
		if useStream {
			var splitter clauseSplitter
			var built strings.Builder
			chunkIndex := 0
			result, err := streamBackend.TranslateStream(ctx, input, s.model, func(delta string) {
				chunks := splitter.Push(delta)
				if len(chunks) == 0 {
					return
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				for _, ch := range chunks {
					built.WriteString(ch)
					if !s.emitUserTTSLocked(item, job, chunkIndex, ch, built.String(), false, nil) {
						return
					}
					chunkIndex++
				}
			})
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.closed || s.userJob != job || s.generation != job.generation {
				return
			}
			if err != nil || ctx.Err() != nil || !validText(result.Text) {
				s.userJob = nil
				s.userBlocked = true
				s.recovery("user", "translation_error", "번역에 실패해 일본어 출력이 멈췄습니다. 원문을 확인하고 일본어 음성 중단을 눌러 다시 말해 주세요.")
				return
			}
			tail := splitter.Flush()
			warnings := mergeWarnings(CheckASRSuspicion("user", item.text), CheckTranslationNumbers(item.text, result.Text))
			if len(tail) == 0 && chunkIndex == 0 {
				tail = []string{result.Text}
			}
			for i, ch := range tail {
				built.WriteString(ch)
				isLast := i == len(tail)-1
				var chunkWarnings []Warning
				full := built.String()
				if isLast {
					chunkWarnings = warnings
					full = result.Text
				}
				if !s.emitUserTTSLocked(item, job, chunkIndex, ch, full, isLast, chunkWarnings) {
					s.userJob = nil
					return
				}
				chunkIndex++
			}
			s.userJob = nil
			s.drainUser()
			return
		}

		result, err := s.backend.Translate(ctx, input, s.model)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.userJob != job || s.generation != job.generation {
			return
		}
		if err != nil || ctx.Err() != nil || !validText(result.Text) {
			s.userJob = nil
			s.userBlocked = true
			s.recovery("user", "translation_error", "번역에 실패해 일본어 출력이 멈췄습니다. 원문을 확인하고 일본어 음성 중단을 눌러 다시 말해 주세요.")
			return
		}
		warnings := mergeWarnings(CheckASRSuspicion("user", item.text), CheckTranslationNumbers(item.text, result.Text))
		if !s.emitUserTTSLocked(item, job, 0, result.Text, result.Text, true, warnings) {
			s.userJob = nil
			return
		}
		s.userJob = nil
		s.drainUser()
	}()
}
