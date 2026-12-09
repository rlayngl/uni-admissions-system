package main

import (
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

func (a *App) aiCompletenessCheck(w http.ResponseWriter, r *http.Request, p *Principal) {
	if p.Role != "USER" {
		fail(w, http.StatusForbidden, "operation not permitted")
		return
	}
	if !a.rateLimit(w, r, "ai-completeness:"+p.ID, 5, time.Minute) {
		return
	}

	var in struct{}
	if err := decode(w, r, &in); err != nil {
		fail(w, http.StatusBadRequest, "invalid request")
		return
	}

	applicationID := r.PathValue("application_id")
	if !validUUID(applicationID) {
		fail(w, http.StatusNotFound, "application not found")
		return
	}
	if a.llm == nil {
		log.Printf("local LLM is not configured request_id=%s", r.Header.Get("X-Request-ID"))
		fail(w, http.StatusServiceUnavailable, "local language model is unavailable")
		return
	}

	ownerLookup := a.userIDCrypto.Lookup(p.ID)
	var documentTypeCode, documentTypeName, comment string
	err := a.db.QueryRow(
		r.Context(),
		`SELECT dt.code, dt.name, COALESCE(a.comment, '')
		 FROM applications a
		 JOIN document_types dt USING (document_type_id)
		 WHERE a.application_id = $1::uuid
		   AND a.owner_user_id_lookup = $2`,
		applicationID,
		ownerLookup,
	).Scan(&documentTypeCode, &documentTypeName, &comment)

	if errors.Is(err, pgx.ErrNoRows) {
		a.audit(r.Context(), p, "ai_completeness_check_denied", "application", applicationID, "denied", r, nil)
		fail(w, http.StatusNotFound, "application not found")
		return
	}
	if err != nil {
		log.Printf("AI application lookup failed request_id=%s: %v", r.Header.Get("X-Request-ID"), err)
		fail(w, http.StatusInternalServerError, "internal error")
		return
	}

	result, latency, err := a.llm.AnalyzeCompleteness(r.Context(), documentTypeCode, documentTypeName, comment)
	if err != nil {
		switch {
		case errors.Is(err, errLocalModelTimeout):
			a.audit(r.Context(), p, "ai_completeness_check", "application", applicationID, "timeout", r, map[string]any{"model": a.llm.model})
			log.Printf("local LLM timed out application_id=%s request_id=%s", applicationID, r.Header.Get("X-Request-ID"))
			fail(w, http.StatusGatewayTimeout, "local language model request timed out")
		case errors.Is(err, errLocalModelUnavailable):
			a.audit(r.Context(), p, "ai_completeness_check", "application", applicationID, "unavailable", r, map[string]any{"model": a.llm.model})
			log.Printf("local LLM unavailable application_id=%s request_id=%s: %v", applicationID, r.Header.Get("X-Request-ID"), err)
			fail(w, http.StatusServiceUnavailable, "local language model is unavailable; check Ollama and the configured model")
		default:
			a.audit(r.Context(), p, "ai_completeness_check", "application", applicationID, "invalid_model_response", r, map[string]any{"model": a.llm.model})
			log.Printf("local LLM returned invalid response application_id=%s request_id=%s: %v", applicationID, r.Header.Get("X-Request-ID"), err)
			fail(w, http.StatusBadGateway, "local language model returned an invalid response")
		}
		return
	}

	a.audit(r.Context(), p, "ai_completeness_check", "application", applicationID, "success", r, map[string]any{
		"model":      a.llm.model,
		"assessment": result.Assessment,
		"latency_ms": latency.Milliseconds(),
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"provider":   "ollama-local",
		"model":      a.llm.model,
		"latency_ms": latency.Milliseconds(),
		"analysis":   result,
		"notice":     "Результат является рекомендацией. Проверка не подтверждает полноту юридически значимых сведений и не изменяет статус заявки.",
	})
}
