package main

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// aiCompletenessCheck анализирует черновик заявки.
// Функция не создаёт, не изменяет и не сохраняет заявку.
func (a *App) aiCompletenessCheck(w http.ResponseWriter, r *http.Request, p *Principal) {
	if p.Role != "USER" {
		fail(w, http.StatusForbidden, "operation not permitted")
		return
	}

	if !a.rateLimit(w, r, "ai-completeness:"+p.ID, 5, time.Minute) {
		return
	}

	var in struct {
		DocumentTypeCode string `json:"document_type_code"`
		Comment          string `json:"comment"`
	}

	if err := decode(w, r, &in); err != nil {
		fail(w, http.StatusBadRequest, "invalid request")
		return
	}

	in.DocumentTypeCode = strings.TrimSpace(in.DocumentTypeCode)
	in.Comment = strings.TrimSpace(in.Comment)

	if in.DocumentTypeCode == "" {
		fail(w, http.StatusBadRequest, "document_type_code is required")
		return
	}

	if len([]rune(in.Comment)) > 2000 {
		fail(w, http.StatusBadRequest, "comment must not exceed 2000 characters")
		return
	}

	if a.llm == nil {
		log.Printf(
			"local LLM is not configured request_id=%s",
			r.Header.Get("X-Request-ID"),
		)
		fail(w, http.StatusServiceUnavailable, "local language model is unavailable")
		return
	}

	// Проверяем, что выбранный тип документа существует и активен.
	documentType, err := a.getDocumentType(r.Context(), in.DocumentTypeCode)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			fail(w, http.StatusUnprocessableEntity, "document type unavailable")
			return
		}

		log.Printf(
			"AI document type lookup failed request_id=%s: %v",
			r.Header.Get("X-Request-ID"),
			err,
		)
		fail(w, http.StatusInternalServerError, "internal error")
		return
	}

	if !documentType.Active {
		fail(w, http.StatusUnprocessableEntity, "document type unavailable")
		return
	}

	// Получаем название типа документа для контекста модели.
	var documentTypeName string
	err = a.db.QueryRow(
		r.Context(),
		`SELECT name FROM document_types WHERE document_type_id = $1`,
		documentType.ID,
	).Scan(&documentTypeName)

	if err != nil {
		log.Printf(
			"AI document type name lookup failed request_id=%s: %v",
			r.Header.Get("X-Request-ID"),
			err,
		)
		fail(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Передаём модели только тип документа и текст чернового комментария.
	result, latency, err := a.llm.AnalyzeCompleteness(
		r.Context(),
		documentType.Code,
		documentTypeName,
		in.Comment,
	)

	if err != nil {
		switch {
		case errors.Is(err, errLocalModelTimeout):
			a.audit(
				r.Context(), p,
				"ai_draft_analysis",
				"application_draft", "",
				"error", r, map[string]any{
					"model":  a.llm.model,
					"reason": "timeout",
				},
			)

			log.Printf(
				"local LLM timed out request_id=%s",
				r.Header.Get("X-Request-ID"),
			)
			fail(w, http.StatusGatewayTimeout, "local language model request timed out")

		case errors.Is(err, errLocalModelUnavailable):
			a.audit(
				r.Context(), p,
				"ai_draft_analysis",
				"application_draft", "",
				"error", r, map[string]any{
					"model":  a.llm.model,
					"reason": "unavailable",
				},
			)

			log.Printf(
				"local LLM unavailable request_id=%s: %v",
				r.Header.Get("X-Request-ID"),
				err,
			)
			fail(
				w,
				http.StatusServiceUnavailable,
				"local language model is unavailable; check Ollama and the configured model",
			)

		default:
			a.audit(
				r.Context(), p,
				"ai_draft_analysis",
				"application_draft", "",
				"error", r, map[string]any{
					"model":  a.llm.model,
					"reason": "invalid_model_response",
				},
			)

			log.Printf(
				"local LLM returned invalid response request_id=%s: %v",
				r.Header.Get("X-Request-ID"),
				err,
			)
			fail(
				w,
				http.StatusBadGateway,
				"local language model returned an invalid response",
			)
		}
		return
	}

	a.audit(
		r.Context(), p,
		"ai_draft_analysis",
		"application_draft", "",
		"success", r, map[string]any{
			"model":      a.llm.model,
			"assessment": result.Assessment,
			"latency_ms": latency.Milliseconds(),
		},
	)

	writeJSON(w, http.StatusOK, map[string]any{
		"provider":   "ollama-local",
		"model":      a.llm.model,
		"latency_ms": latency.Milliseconds(),
		"analysis":   result,
		"notice":     "Результат является рекомендацией. AI-анализ не создаёт и не изменяет заявку и не принимает решений о её одобрении или отклонении.",
	})
}
