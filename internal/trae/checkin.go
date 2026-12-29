package trae

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// CheckinResult describes the outcome of a Trae CN daily check-in attempt.
type CheckinResult struct {
	Outcome string `json:"outcome"` // claimed | done | inactive | ineligible | failed
	Credit  int    `json:"credit,omitempty"`
	Message string `json:"message,omitempty"`
}

type checkinStatusResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Enable       bool `json:"enable"`
		CheckedIn    bool `json:"checked_in"`
		Credits      int  `json:"credits"`
		ExtraCredits int  `json:"extra_credits"`
	} `json:"data"`
	Enable       *bool `json:"enable"`
	CheckedIn    *bool `json:"checked_in"`
	Credits      *int  `json:"credits"`
	ExtraCredits *int  `json:"extra_credits"`
}

func (r checkinStatusResp) enable() bool {
	if r.Enable != nil {
		return *r.Enable
	}
	return r.Data.Enable
}

func (r checkinStatusResp) checkedIn() bool {
	if r.CheckedIn != nil {
		return *r.CheckedIn
	}
	return r.Data.CheckedIn
}

func (r checkinStatusResp) credits() int {
	if r.Credits != nil {
		return *r.Credits
	}
	if r.Data.Credits > 0 {
		return r.Data.Credits
	}
	if r.ExtraCredits != nil {
		return *r.ExtraCredits
	}
	return r.Data.ExtraCredits
}

// Checkin runs the Trae CN daily check-in flow:
//  1. Read status; if disabled return "inactive", if already checked in return "done".
//  2. POST claim with {"req_source":1}.
//  3. Handle 9095 (device already checked in today) and 9074 (device rejected) as "ineligible".
//  4. Read status back to confirm: only report "claimed" when the read-back says checked_in=true.
func (c *Client) Checkin(ctx context.Context, a AuthState) (CheckinResult, error) {
	status, err := c.checkinStatus(ctx, a)
	if err != nil {
		return CheckinResult{Outcome: "failed", Message: err.Error()}, err
	}
	if !status.enable() {
		return CheckinResult{Outcome: "inactive", Message: "daily check-in is disabled"}, nil
	}
	if status.checkedIn() {
		return CheckinResult{Outcome: "done", Credit: status.credits(), Message: "already checked in today"}, nil
	}

	claimCode, claimMsg, claimCredit, err := c.checkinClaim(ctx, a)
	if err != nil {
		return CheckinResult{Outcome: "failed", Message: err.Error()}, err
	}
	if claimCode == 9095 {
		return CheckinResult{Outcome: "ineligible", Message: "device already checked in today (code 9095)"}, nil
	}
	if claimCode == 9074 {
		return CheckinResult{Outcome: "ineligible", Message: "check-in rejected for this device (code 9074)"}, nil
	}
	if claimCode != 0 {
		msg := claimMsg
		if msg == "" {
			msg = fmt.Sprintf("check-in failed (code %d)", claimCode)
		}
		return CheckinResult{Outcome: "failed", Message: msg}, fmt.Errorf("trae check-in code %d: %s", claimCode, msg)
	}

	// Read back status: Trae may return code 0 without actually crediting the day.
	after, err := c.checkinStatus(ctx, a)
	if err != nil {
		return CheckinResult{Outcome: "failed", Message: err.Error()}, err
	}
	if !after.checkedIn() {
		return CheckinResult{Outcome: "ineligible", Message: "claim returned code 0 but status still shows not checked in"}, nil
	}
	credit := claimCredit
	if credit <= 0 {
		credit = after.credits()
	}
	return CheckinResult{Outcome: "claimed", Credit: credit, Message: "checked in"}, nil
}

func (c *Client) checkinStatus(ctx context.Context, a AuthState) (checkinStatusResp, error) {
	endpoint := strings.TrimRight(c.site().AuthHost, "/") + CheckinStatusPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(`{"req_source":1}`)))
	if err != nil {
		return checkinStatusResp{}, fmt.Errorf("create check-in status request: %w", err)
	}
	setCheckinHeaders(req, a)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return checkinStatusResp{}, fmt.Errorf("check-in status request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return checkinStatusResp{}, fmt.Errorf("read check-in status: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return checkinStatusResp{}, fmt.Errorf("check-in status unauthorized (HTTP 401)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return checkinStatusResp{}, fmt.Errorf("check-in status HTTP %d", resp.StatusCode)
	}
	var out checkinStatusResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return checkinStatusResp{}, fmt.Errorf("decode check-in status: %w", err)
	}
	if out.Code != 0 {
		return checkinStatusResp{}, fmt.Errorf("check-in status code %d: %s", out.Code, out.Message)
	}
	return out, nil
}

func (c *Client) checkinClaim(ctx context.Context, a AuthState) (code int, msg string, credit int, err error) {
	endpoint := strings.TrimRight(c.site().AuthHost, "/") + CheckinClaimPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(`{"req_source":1}`)))
	if err != nil {
		return 0, "", 0, fmt.Errorf("create check-in claim request: %w", err)
	}
	setCheckinHeaders(req, a)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, "", 0, fmt.Errorf("check-in claim request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, "", 0, fmt.Errorf("read check-in claim: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return 0, "", 0, fmt.Errorf("check-in claim unauthorized (HTTP 401)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, "", 0, fmt.Errorf("check-in claim HTTP %d", resp.StatusCode)
	}
	var out checkinStatusResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, "", 0, fmt.Errorf("decode check-in claim: %w", err)
	}
	return out.Code, out.Message, out.credits(), nil
}

func setCheckinHeaders(req *http.Request, a AuthState) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+a.AccessToken)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) TRAE-SOLO-CN/"+ClientVersion+" Chrome/120.0.6099.291 Electron/28.2.10 Safari/537.36")
	req.Header.Set("x-device-id", a.DeviceID)
	req.Header.Set("x-device-brand", DeviceBrand)
	req.Header.Set("x-device-type", "windows")
	req.Header.Set("x-os-version", "Windows 10")
	req.Header.Set("x-app-version", ClientVersion)
}
