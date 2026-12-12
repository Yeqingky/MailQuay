package httpapi

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/compose"
	"github.com/Yeqingky/MailQuay/internal/httpapi/oapi"
	"github.com/Yeqingky/MailQuay/internal/search"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

func (s *Server) ListTasks(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListTasks(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	tasks := make([]oapi.Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, mapTask(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (s *Server) DeleteTasks(w http.ResponseWriter, r *http.Request, params oapi.DeleteTasksParams) {
	if len(params.Type) == 0 {
		s.error(w, r, http.StatusBadRequest, "invalid_type", "Task type is required.")
		return
	}
	var accountID *uuid.UUID
	if params.AccountId != nil {
		parsed, ok := toUUID(*params.AccountId)
		if !ok {
			s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid account id.")
			return
		}
		accountID = &parsed
	}
	if err := s.store.DeleteTasksByType(r.Context(), sqlcgen.DeleteTasksByTypeParams{
		Types: params.Type, AccountID: accountID,
	}); err != nil {
		s.internal(w, r, err)
		return
	}
	s.hub.Publish("task.removed", map[string]any{"type": params.Type[0]})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) DeleteTask(w http.ResponseWriter, r *http.Request, id openapiUUID) {
	taskID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid task id.")
		return
	}
	if _, err := s.store.GetTask(r.Context(), taskID); err != nil {
		s.error(w, r, http.StatusNotFound, "not_found", "Task not found.")
		return
	}
	if err := s.store.DeleteTask(r.Context(), taskID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.hub.Publish("task.removed", map[string]any{"taskId": taskID.String()})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) DismissTask(w http.ResponseWriter, r *http.Request, id openapiUUID) {
	taskID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid task id.")
		return
	}
	if _, err := s.store.GetTask(r.Context(), taskID); err != nil {
		s.error(w, r, http.StatusNotFound, "not_found", "Task not found.")
		return
	}
	if err := s.store.DismissTask(r.Context(), taskID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.hub.Publish("task.removed", map[string]any{"taskId": taskID.String()})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) RetryTask(w http.ResponseWriter, r *http.Request, id openapiUUID) {
	taskID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid task id.")
		return
	}
	task, err := s.store.GetTask(r.Context(), taskID)
	if err != nil {
		s.error(w, r, http.StatusNotFound, "not_found", "Task not found.")
		return
	}
	if task.Status != "failed" {
		s.error(w, r, http.StatusBadRequest, "not_failed", "Only failed tasks can be retried.")
		return
	}
	switch task.Type {
	case "outbox_send":
		if task.AccountID == nil {
			s.error(w, r, http.StatusConflict, "not_retryable", "Delivery unavailable.")
			return
		}
		if err := s.compose.RetryDeliveryTask(r.Context(), taskID, *task.AccountID); err != nil {
			if errors.Is(err, compose.ErrNotRetryable) {
				s.error(w, r, http.StatusConflict, "not_retryable", "Delivery unavailable.")
				return
			}
			s.internal(w, r, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	case "scope_reconcile":
		if task.AccountID == nil {
			s.error(w, r, http.StatusConflict, "not_retryable", "Account unavailable.")
			return
		}
		s.sync.ReconcileScope(r.Context(), *task.AccountID)
		w.WriteHeader(http.StatusAccepted)
		return
	case "mark_cache":
		queued, err := s.sync.RetryMarkedBody(r.Context(), taskID)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if !queued {
			s.error(w, r, http.StatusConflict, "not_retryable", "Marked message unavailable.")
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	case "account_purge":
		if task.AccountID == nil || s.accounts.OnDeleted == nil {
			s.error(w, r, http.StatusConflict, "not_retryable", "Cleanup unavailable.")
			return
		}
		acct, err := s.store.GetAccount(r.Context(), *task.AccountID)
		if err != nil || acct.DeletedAt == nil {
			s.error(w, r, http.StatusConflict, "not_retryable", "Cleanup unavailable.")
			return
		}
		s.accounts.OnDeleted(r.Context(), acct.ID)
	case "search_index":
		if s.reindex == nil {
			s.error(w, r, http.StatusServiceUnavailable, "search_unavailable", "The search index is not available.")
			return
		}
		if _, err := s.reindex(r.Context()); err != nil {
			if errors.Is(err, search.ErrRebuildInProgress) {
				s.error(w, r, http.StatusConflict, "rebuild_in_progress", "A search index rebuild is already running.")
				return
			}
			s.internal(w, r, err)
			return
		}
	default:
		if task.AccountID != nil {
			s.sync.TriggerAccount(*task.AccountID)
		}
	}
	_ = s.store.DismissTask(r.Context(), taskID)
	s.hub.Publish("task.removed", map[string]any{"taskId": taskID.String()})
	w.WriteHeader(http.StatusAccepted)
}
