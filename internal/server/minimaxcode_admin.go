package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/minimaxcode"
	"github.com/pw/llmgw/internal/netproxy"
	"github.com/pw/llmgw/internal/store"
)

// miniMaxCodeSite returns the MiniMax Code site of an instance preset.
func miniMaxCodeSite(presetID string) (minimaxcode.Site, bool) {
	switch presetID {
	case "minimax-code":
		return minimaxcode.Sites["minimax-code"], true
	case "minimax-code-global":
		return minimaxcode.Sites["minimax-code-global"], true
	default:
		return minimaxcode.Site{}, false
	}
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
		return nil, nil, err
	}
	parsed, err := url.Parse(strings.TrimSpace(plain))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return netproxy.WithURL(ctx, parsed), cancel, nil
}

// checkinMiniMaxCodeInstance runs one daily check-in pass for a minimax-code
// instance whose auto check-in toggle is enabled.
func (s *Server) checkinMiniMaxCodeInstance(parent context.Context, instanceID int64) {
	rec, err := s.findInstanceRecord(instanceID)
	if err != nil {
		return
	}
	if !rec.MiniMaxCodeAutoCheckin {
		return
	}
	s.runMiniMaxCodeCheckin(parent, *rec, false)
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
		s.log.Warn("MiniMax Code check-in failed", "instance", rec.Name, "err", err)
		writeAdminError(w, http.StatusBadGateway, err.Error())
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
		return minimaxcode.CheckinResult{}, err
	}
	ctx, cancel, err := s.miniMaxCodeContext(parent, rec)
	if err != nil {
		return minimaxcode.CheckinResult{}, err
	}
	defer cancel()

	client := minimaxcode.NewClient()
	if s.miniMaxCodeHTTP != nil {
		client.HTTP = s.miniMaxCodeHTTP
	}
	client.ResolveURL = s.miniMaxCodeResolveURL
	result, err := client.Checkin(ctx, site, access, "")
	if err != nil {
		return minimaxcode.CheckinResult{}, err
	}
	if update && (result.Outcome == "claimed" || result.Outcome == "done") {
		if err := s.store.SetInstanceMiniMaxCodeLastCheckinDate(rec.ID, workBuddyCheckinDay(time.Now())); err != nil {
			s.log.Warn("MiniMax Code check-in: save date failed", "instance", rec.Name, "err", err)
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
		if rec.MiniMaxCodeLastCheckinDate == today {
			continue
		}
		if _, err := s.runMiniMaxCodeCheckin(parent, rec, true); err != nil {
			s.log.Warn("MiniMax Code daily check-in failed", "instance", rec.Name, "err", err)
		}
	}
}
