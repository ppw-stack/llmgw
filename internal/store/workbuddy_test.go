package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/secret"
	"github.com/pw/llmgw/internal/workbuddy"
)

func TestWorkBuddyAuthTokenIsUsedForTopology(t *testing.T) {
	t.Parallel()
	st := testStore(t)
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateInstance(InstanceSpec{
		Name:   "wb",
		Preset: "workbuddy",
		Endpoints: []config.Endpoint{
			{Protocol: config.ProtocolOpenAI, BaseURL: "https://www.workbuddy.cn/v2"},
		},
		Models: []string{"hy4.1-flash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	auth := workbuddy.StoredAuth{
		AccessToken:  "wb-access-token",
		RefreshToken: "wb-refresh-token",
		ExpiresAt:    time.Now().Add(time.Hour).UTC(),
		Account:      workbuddy.Account{UID: "u1"},
	}
	raw, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := box.Encrypt(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetInstanceWorkBuddyAuth(rec.ID, encrypted); err != nil {
		t.Fatal(err)
	}

	instances, _, err := st.Topology(box)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 1 || instances[0].APIKey != "wb-access-token" {
		t.Fatalf("runtime instances = %+v", instances)
	}
	if len(instances[0].APIKeys) != 1 || instances[0].APIKeys[0] != "wb-access-token" {
		t.Fatalf("runtime APIKeys = %v", instances[0].APIKeys)
	}

	if err := st.SetInstanceWorkBuddyAuth(rec.ID, ""); err != nil {
		t.Fatal(err)
	}
	instances, _, err = st.Topology(box)
	if err != nil {
		t.Fatal(err)
	}
	if instances[0].APIKey != "" {
		t.Fatalf("cleared auth still supplied a key: %q", instances[0].APIKey)
	}
}

func TestWorkBuddyMultipleAccountsSupplyAllKeys(t *testing.T) {
	t.Parallel()
	st := testStore(t)
	box, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateInstance(InstanceSpec{
		Name:   "wb",
		Preset: "workbuddy",
		Endpoints: []config.Endpoint{
			{Protocol: config.ProtocolOpenAI, BaseURL: "https://www.workbuddy.cn/v2"},
		},
		Models: []string{"hy4.1-flash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	testToken := func(t *testing.T) string {
		t.Helper()
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(b)
	}
	at1, rt1 := testToken(t), testToken(t)
	at2, rt2 := testToken(t), testToken(t)
	first := workbuddy.NewStoredAuth(&workbuddy.Token{AccessToken: at1, RefreshToken: rt1, Domain: "www.workbuddy.cn"}, &workbuddy.Account{UID: "u-1"}, now)
	expiry := now.Add(24 * time.Hour).UTC().Truncate(time.Second)
	first.Credits = &workbuddy.CreditsInfo{Remaining: 10, Total: 20, Used: 10, EarliestExpiry: expiry.Format(time.RFC3339)}
	accounts := []workbuddy.StoredAuth{
		first,
		workbuddy.NewStoredAuth(&workbuddy.Token{AccessToken: at2, RefreshToken: rt2, Domain: "www.workbuddy.cn"}, &workbuddy.Account{UID: "u-2", EnterpriseID: "ent-2"}, now),
	}
	raw, err := workbuddy.EncodeStoredAccounts(accounts)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := box.Encrypt(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetInstanceWorkBuddyAuth(rec.ID, encrypted); err != nil {
		t.Fatal(err)
	}
	instances, _, err := st.Topology(box)
	if err != nil {
		t.Fatal(err)
	}
	if instances[0].APIKey != at1 {
		t.Fatalf("APIKey = %q, want %q", instances[0].APIKey, at1)
	}
	if len(instances[0].APIKeys) != 2 || instances[0].APIKeys[0] != at1 || instances[0].APIKeys[1] != at2 {
		t.Fatalf("APIKeys = %v, want [%s %s]", instances[0].APIKeys, at1, at2)
	}
	if len(instances[0].Accounts) != 2 {
		t.Fatalf("Accounts = %+v", instances[0].Accounts)
	}
	if instances[0].Accounts[0].UID != "u-1" || instances[0].Accounts[0].Domain != "www.workbuddy.cn" {
		t.Fatalf("first account = %+v", instances[0].Accounts[0])
	}
	if !instances[0].Accounts[0].CreditsExpireAt.Equal(expiry) {
		t.Fatalf("first account credits expiry = %v, want %v", instances[0].Accounts[0].CreditsExpireAt, expiry)
	}
	if instances[0].Accounts[1].UID != "u-2" || instances[0].Accounts[1].EnterpriseID != "ent-2" {
		t.Fatalf("second account = %+v", instances[0].Accounts[1])
	}
}

func TestWorkBuddyAuthColumnIsMigrated(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE instances (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := migrateInstanceWorkBuddyAuth(ctx, db, nil); err != nil {
		t.Fatal(err)
	}
	cols, err := tableColumns(ctx, db, "instances")
	if err != nil {
		t.Fatal(err)
	}
	if !cols["workbuddy_auth_enc"] {
		t.Fatal("workbuddy_auth_enc column was not added")
	}
	// Running it again must be a no-op.
	if err := migrateInstanceWorkBuddyAuth(ctx, db, nil); err != nil {
		t.Fatal(err)
	}
}

func TestWorkBuddyAutoCheckinFlagRoundTrip(t *testing.T) {
	t.Parallel()
	st := testStore(t)
	rec, err := st.CreateInstance(InstanceSpec{
		Name:   "wb",
		Preset: "workbuddy",
		Endpoints: []config.Endpoint{
			{Protocol: config.ProtocolOpenAI, BaseURL: "https://www.workbuddy.cn/v2"},
		},
		Models:               []string{"hy4.1-flash"},
		WorkBuddyAutoCheckin: true,
		WorkBuddyAutoTravel:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	records, err := st.ListInstanceRecords()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || !records[0].WorkBuddyAutoCheckin || !records[0].WorkBuddyAutoTravel {
		t.Fatalf("records after create = %+v", records)
	}
	spec := rec.InstanceSpec
	spec.WorkBuddyAutoCheckin = false
	spec.WorkBuddyAutoTravel = false
	if err := st.UpdateInstance(rec.ID, spec); err != nil {
		t.Fatal(err)
	}
	records, err = st.ListInstanceRecords()
	if err != nil {
		t.Fatal(err)
	}
	if records[0].WorkBuddyAutoCheckin || records[0].WorkBuddyAutoTravel {
		t.Fatalf("auto checkin/travel flags were not cleared: %+v", records[0])
	}
}
