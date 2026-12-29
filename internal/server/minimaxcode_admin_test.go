package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// createMiniMaxCodeInstance creates a minimax-code instance through the admin
// API and returns its id.
func createMiniMaxCodeInstance(t *testing.T, baseURL, presetID string) int64 {
	t.Helper()
	key := testAPIKey("TEST_MINIMAX_CODE_API_KEY", "minimax-code")
	resp := adminRequest(t, http.MethodPost, baseURL+"/admin/api/instances",
		`{"name":"mm","api_key":"`+key+`","preset":"`+presetID+`","models":["MiniMax-M4"],"minimax_code_auto_checkin":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	var view instanceView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view.ID
}

func pointMiniMaxCodeAt(t *testing.T, srv *Server, fake *fakeMiniMaxCodeServer) {
	t.Helper()
	base, _ := url.Parse(fake.URL)
	srv.miniMaxCodeHTTP = fake.Client()
	srv.miniMaxCodeResolveURL = func(raw string) string {
		in, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		in.Scheme = base.Scheme
		in.Host = base.Host
		return in.String()
	}
}

func TestMiniMaxCodeManualCheckin(t *testing.T) {
	t.Parallel()
	fake := newFakeMiniMaxCodeServer(t, 1, 5)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	pointMiniMaxCodeAt(t, srv, fake)
	id := createMiniMaxCodeInstance(t, gw.URL, "minimax-code")

	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances/"+itoa(id)+"/minimax-code/checkin", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("checkin = %d %s", resp.StatusCode, body)
	}
	var payload struct {
		Outcome string `json:"outcome"`
		Credit  int64  `json:"credit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Outcome != "claimed" || payload.Credit != 5 {
		t.Fatalf("payload = %+v", payload)
	}
	got, err := st.GetInstanceRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.MiniMaxCodeLastCheckinDate.IsZero() {
		t.Fatal("last check-in date was not recorded")
	}
}

func TestMiniMaxCodeAutoCheckin(t *testing.T) {
	t.Parallel()
	fake := newFakeMiniMaxCodeServer(t, 1, 5)
	gw, st, _, srv := setupConfigServer(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"up-1"}, nil)
	pointMiniMaxCodeAt(t, srv, fake)
	id := createMiniMaxCodeInstance(t, gw.URL, "minimax-code")

	srv.checkinMiniMaxCodeOnce(context.Background())
	got, err := st.GetInstanceRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.MiniMaxCodeLastCheckinDate.IsZero() {
		t.Fatal("auto check-in did not record the date")
	}
	// A second run on the same day skips the instance.
	before := fake.claimCalls
	srv.checkinMiniMaxCodeOnce(context.Background())
	if fake.claimCalls != before {
		t.Fatalf("check-in ran twice in one day: claims = %d", fake.claimCalls)
	}
}

func TestMiniMaxCodeAutoCheckinRejectedOnOtherPresets(t *testing.T) {
	t.Parallel()
	gw, _, _ := setup(t, nil, func(w http.ResponseWriter, r *http.Request) {}, []string{"k"})
	key := testAPIKey("TEST_OPENCODE_API_KEY", "opencode")
	resp := adminRequest(t, http.MethodPost, gw.URL+"/admin/api/instances",
		`{"name":"go","api_key":"`+key+`","preset":"opencode-go","models":["glm-5.3"],"minimax_code_auto_checkin":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
}

// fakeMiniMaxCodeServer answers the account API endpoints used by check-in.
type fakeMiniMaxCodeServer struct {
	*httptest.Server
	claimCalls int
}

func newFakeMiniMaxCodeServer(t *testing.T, claimResult, points int64) *fakeMiniMaxCodeServer {
	t.Helper()
	f := &fakeMiniMaxCodeServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/api/user/info":
			_, _ = io.WriteString(w, `{"data":{"userInfo":{"realUserID":"u-1"}}}`)
		case "/minimax-cloud/api/v1/signin/status":
			_, _ = io.WriteString(w, `{"data":{"days":[
				{"day_no":1,"status":3},{"day_no":2,"status":3},{"day_no":3,"status":3},
				{"day_no":4,"status":3},{"day_no":5,"status":3},{"day_no":6,"status":3},
				{"day_no":7,"is_today":true,"status":2,"points":5}]}}`)
		case "/minimax-cloud/api/v1/signin/claim":
			f.claimCalls++
			_, _ = io.WriteString(w, `{"data":{"claim_result":`+itoa(claimResult)+`,"points":`+itoa(points)+`}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Server.Close)
	return f
}
