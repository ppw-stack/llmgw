package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/minimaxcode"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/store"
)

// miniMaxCodeCheckinDay renders the stored check-in day for the admin API.
func miniMaxCodeCheckinDay(day time.Time) string {
	if day.IsZero() {
		return ""
	}
	return workBuddyCheckinDay(day)
}

// miniMaxCodeSite returns the MiniMax Code site of an instance preset.
func miniMaxCodeSite(presetID string) (minimaxcode.Site, bool) {
	return minimaxcode.SiteByID(presetID)
}

// miniMaxCodeContext attaches the instance's proxy and a deadline to ctx.
func (s *Server) miniMaxCodeContext(parent context.Context, rec store.InstanceRecord) (context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	if strings.TrimSpace(rec.EncryptedProxyURL) == "" {
		return ctx, cancel, nil
	}
	plain, err := s.box.Decrypt(rec.EncryptedProxyURL)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("decrypt proxy URL: %w", err)
	}
	parsed, err := url.Parse(strings.TrimSpace(plain))
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("parse proxy URL: %w", err)
	}
	return netproxy.WithURL(ctx, parsed), cancel, nil
}

// checkinMiniMaxCodeInstance runs one daily check-in pass for a minimax-code
// instance whose auto check-in toggle is enabled.
func (s *Server) checkinMiniMaxCodeInstance(parent context.Context, instanceID int64) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		s.log.Warn("MiniMax Code auto check-in: instance lookup failed", "instance_id", instanceID, "err", err)
		return
	}
	if !rec.MiniMaxCodeAutoCheckin {
		return
	}
	if _, err := s.runMiniMaxCodeCheckin(parent, *rec, false); err != nil {
		s.log.Warn("MiniMax Code auto check-in failed", "instance", rec.Name, "err", err)
	}
}

// adminMiniMaxCodeCheckin is the manual check-in endpoint.
func (s *Server) adminMiniMaxCodeCheckin(w http.ResponseWriter, r *http.Request, id *adminIdentity, instanceID int64) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "instance not found")
		return
	}
	if _, ok := miniMaxCodeSite(rec.Preset); !ok {
		writeAdminError(w, http.StatusBadRequest, "check-in is only supported on minimax-code preset instances")
		return
	}
	result, err := s.runMiniMaxCodeCheckin(r.Context(), *rec, true)
	if err != nil {
		s.log.Warn("MiniMax Code check-in failed", "method", r.Method, "path", r.URL.Path, "request_id", requestID(r), "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, "MiniMax Code check-in failed")
		return
	}
	s.audit(r, id.Username, "instance.minimax_code_checkin", rec.Name, result.Outcome)
	writeJSON(w, http.StatusOK, map[string]any{
		"outcome": result.Outcome,
		"credit":  result.Credit,
		"streak":  result.Streak,
		"message": result.Message,
	})
}

// runMiniMaxCodeCheckin performs the check-in for one instance. When update is
// true it records the China-time day on success.
func (s *Server) runMiniMaxCodeCheckin(parent context.Context, rec store.InstanceRecord, update bool) (minimaxcode.CheckinResult, error) {
	site, ok := miniMaxCodeSite(rec.Preset)
	if !ok {
		return minimaxcode.CheckinResult{}, errors.New("not a minimax-code preset instance")
	}
	if strings.TrimSpace(rec.EncryptedKey) == "" {
		return minimaxcode.CheckinResult{}, errors.New("no access token configured")
	}
	access, err := s.box.Decrypt(rec.EncryptedKey)
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("decrypt access token: %w", err)
	}
	ctx, cancel, err := s.miniMaxCodeContext(parent, rec)
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("prepare MiniMax Code request: %w", err)
	}
	defer cancel()

	client := minimaxcode.NewClient()
	if s.miniMaxCodeHTTP != nil {
		client.HTTP = s.miniMaxCodeHTTP
	}
	client.ResolveURL = s.miniMaxCodeResolveURL
	result, err := client.Checkin(ctx, site, access, "")
	if err != nil {
		return minimaxcode.CheckinResult{}, fmt.Errorf("minimax code check-in: %w", err)
	}
	if update && (result.Outcome == "claimed" || result.Outcome == "done") {
		if err := s.store.SetInstanceMiniMaxCodeLastCheckinDate(rec.ID, time.Now()); err != nil {
			return minimaxcode.CheckinResult{}, fmt.Errorf("save MiniMax Code check-in date for instance %d: %w", rec.ID, err)
		}
	}
	return result, nil
}

// checkinMiniMaxCodeOnce runs the daily check-in for every minimax-code
// instance with auto check-in enabled that has not checked in today.
func (s *Server) checkinMiniMaxCodeOnce(parent context.Context) {
	records, err := s.store.ListInstanceRecords()
	if err != nil {
		s.log.Warn("MiniMax Code check-in: list instances failed", "err", err)
		return
	}
	today := workBuddyCheckinDay(time.Now())
	for _, rec := range records {
		if parent.Err() != nil {
			return
		}
		if !isMiniMaxCodePreset(rec.Preset) || !rec.MiniMaxCodeAutoCheckin {
			continue
		}
		if !rec.MiniMaxCodeLastCheckinDate.IsZero() && workBuddyCheckinDay(rec.MiniMaxCodeLastCheckinDate) == today {
			continue
		}
		if _, err := s.runMiniMaxCodeCheckin(parent, rec, true); err != nil {
			s.log.Warn("MiniMax Code daily check-in failed", "instance", rec.Name, "err", err)
		}
	}
}
