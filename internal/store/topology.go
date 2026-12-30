package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/atomcode"
	"github.com/pw/llmgw/internal/autoclaw"
	"github.com/pw/llmgw/internal/config"
	"github.com/pw/llmgw/internal/loomy"
	"github.com/pw/llmgw/internal/minimaxcode"
	"github.com/pw/llmgw/internal/modelmeta"
	"github.com/pw/llmgw/internal/preset"
	"github.com/pw/llmgw/internal/secret"
	"github.com/pw/llmgw/internal/workbuddy"
)

// InstanceSpec is the write form of an instance. The upstream key stays
// encrypted; callers must use Topology to obtain the plaintext form.
type InstanceSpec struct {
	Name         string
	Preset       string
	EncryptedKey string
	// EncryptedQuotaCredential holds the extra credential some vendors need
	// to read the subscription quota. It is empty when the instance has none.
	EncryptedQuotaCredential string
	Endpoints                []config.Endpoint
	Models                   []string
	MaxFails                 int
	CooldownSecs             int
	TimeoutSecs              int
	// AllowPrivateUpstream lets this instance dial loopback/private hosts.
	AllowPrivateUpstream bool
	// SessionHeader is the header the upstream needs for session affinity.
	SessionHeader string
	// FailoverStatuses are extra upstream status codes treated as retryable.
	FailoverStatuses []int
	// EncryptedProxyURL holds the encrypted optional outbound proxy URL.
	EncryptedProxyURL string
	// EncryptedMagpieWeb holds the encrypted management page configuration of
	// a self-hosted magpie gateway. It is empty when the instance has none.
	EncryptedMagpieWeb string
	// EncryptedWorkBuddyAuth holds the encrypted WorkBuddy login session
	// (tokens and account summary). It is empty until the operator logs in.
	EncryptedWorkBuddyAuth string
	// EncryptedWorkBuddyDeviceToken holds the encrypted WorkBuddy
	// X-Device-Token acquisition config (SDK runner / HTTP Feeder settings).
	EncryptedWorkBuddyDeviceToken string
	// WorkBuddyAutoCheckin enables the daily check-in job for the accounts of
	// a workbuddy preset instance.
	WorkBuddyAutoCheckin bool
	// WorkBuddyAutoTravel enables automatic Buddy (猫猫) travel dispatch.
	WorkBuddyAutoTravel bool
	// EncryptedMiniMaxCodeAuth holds the encrypted MiniMax Code OAuth login
	// session (access/refresh tokens and account summary).
	EncryptedMiniMaxCodeAuth string
	// MiniMaxCodeAutoCheckin enables the daily check-in job for a
	// minimax-code preset instance.
	MiniMaxCodeAutoCheckin bool
	// MiniMaxCodeLastCheckinDate is the China-time day of the last successful
	// automatic check-in, so the scheduler runs it once a day. The zero time
	// means no check-in has been recorded.
	MiniMaxCodeLastCheckinDate time.Time
	// EncryptedTraeAuth holds the encrypted Trae CN OAuth session JSON.
	EncryptedTraeAuth string
	// TraeAutoCheckin enables the daily check-in job for a trae-cn instance.
	TraeAutoCheckin bool
	// TraeLastCheckinDate is the China-time day of the last successful or
	// settled Trae CN check-in.
	TraeLastCheckinDate time.Time
	// EncryptedLoomyAuth holds the encrypted Loomy multi-account pool JSON.
	EncryptedLoomyAuth string
	// LoomyAutoCheckin enables the daily website check-in job for accounts of
	// a loomy preset instance.
	LoomyAutoCheckin bool
	// EncryptedAtomCodeAuth holds the encrypted AtomCode multi-account pool JSON.
	EncryptedAtomCodeAuth string
	// AtomCodeAutoCheckin enables the daily CodingPlan check-in/re-claim job
	// for an atomcode preset instance.
	AtomCodeAutoCheckin bool
	// AtomCodeLastCheckinDate is the China-time day of the last settled
	// AtomCode check-in.
	AtomCodeLastCheckinDate time.Time
	// EncryptedAutoClawAuth holds the encrypted AutoClaw CN multi-account pool JSON.
	EncryptedAutoClawAuth string
	// AutoClawAutoCheckin enables the daily check-in card job for accounts of
	// an autoclaw-cn preset instance.
	AutoClawAutoCheckin bool
}

// InstanceRecord is the storage form of an instance.
type InstanceRecord struct {
	ID int64
	InstanceSpec
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ModelInstanceSpec binds a model to one concrete upstream model of one
// instance. The instance is referenced by name because that is how the
// configuration and the admin API speak.
type ModelInstanceSpec struct {
	Instance string
	// Upstream is the model name this candidate sends to the instance.
	Upstream string
	Priority int
	// Windows are the time ranges in which this candidate takes over
	// another priority or is the only candidate allowed to serve the model.
	Windows []config.TimeWindow
}

// ModelSpec is the write form of a model.
type ModelSpec struct {
	Name      string
	Strategy  string
	Metadata  modelmeta.Metadata
	Instances []ModelInstanceSpec
}

// ModelRecord is the storage form of a model.
type ModelRecord struct {
	ID int64
	ModelSpec
	CreatedAt time.Time
	UpdatedAt time.Time
}

// sessionHeaderFor returns the session header an instance sends upstream. A
// stored value wins; otherwise a preset that needs session affinity supplies
// its own, so instances created before the column existed keep working.
func sessionHeaderFor(rec InstanceRecord) string {
	if rec.SessionHeader != "" || rec.Preset == "" {
		return rec.SessionHeader
	}
	if pr, ok := preset.Lookup(rec.Preset); ok {
		return pr.SessionHeader
	}
	return ""
}

func (s *Store) CountInstances() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM instances`).Scan(&n)
	return n, err
}

// instanceRecordColumns lists the columns of an instance read, in the order
// scanInstanceRecord expects them.
const instanceRecordColumns = `id, name, preset, key_enc, quota_cred_enc, endpoints_json, models_json,
	allow_private, session_header, failover_statuses_json, proxy_url_enc, magpie_web_enc, workbuddy_auth_enc,
	workbuddy_device_token_enc, workbuddy_auto_checkin, workbuddy_auto_travel, minimax_code_auth_enc,
	minimax_code_auto_checkin, minimax_code_last_checkin_date, trae_auth_enc, trae_auto_checkin,
	trae_last_checkin_date, loomy_auth_enc, loomy_auto_checkin, atomcode_auth_enc, atomcode_auto_checkin,
	atomcode_last_checkin_date, autoclaw_auth_enc, autoclaw_auto_checkin, max_fails, cooldown_secs, timeout_secs, created_at, updated_at`

// rowScanner is satisfied by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Store) ListInstanceRecords() ([]InstanceRecord, error) {
	rows, err := s.db.Query(`SELECT ` + instanceRecordColumns + ` FROM instances ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InstanceRecord
	for rows.Next() {
		rec, err := scanInstanceRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetInstanceRecord returns the stored form of one instance, or ErrNotFound.
// Callers that already know the id use it instead of scanning every instance.
func (s *Store) GetInstanceRecord(id int64) (*InstanceRecord, error) {
	rec, err := scanInstanceRecord(s.db.QueryRow(`SELECT `+instanceRecordColumns+` FROM instances WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// scanInstanceRecord decodes one instance row, including its JSON columns.
func scanInstanceRecord(row rowScanner) (InstanceRecord, error) {
	var (
		rec                 InstanceRecord
		endpoints           string
		models              string
		allowPrivate        int
		autoCheckin         int
		autoTravel          int
		mmAutoCheckin       int
		lastCheckin         string
		traeAutoCheckin     int
		traeLastCheckin     string
		loomyAutoCheckin    int
		atomCodeAutoCheckin int
		atomCodeLastCheckin string
		autoClawAutoCheckin int
		statuses            string
		created             string
		updated             string
	)
	if err := row.Scan(&rec.ID, &rec.Name, &rec.Preset, &rec.EncryptedKey, &rec.EncryptedQuotaCredential,
		&endpoints, &models, &allowPrivate, &rec.SessionHeader, &statuses, &rec.EncryptedProxyURL,
		&rec.EncryptedMagpieWeb, &rec.EncryptedWorkBuddyAuth, &rec.EncryptedWorkBuddyDeviceToken,
		&autoCheckin, &autoTravel, &rec.EncryptedMiniMaxCodeAuth, &mmAutoCheckin, &lastCheckin,
		&rec.EncryptedTraeAuth, &traeAutoCheckin, &traeLastCheckin,
		&rec.EncryptedLoomyAuth, &loomyAutoCheckin,
		&rec.EncryptedAtomCodeAuth, &atomCodeAutoCheckin, &atomCodeLastCheckin,
		&rec.EncryptedAutoClawAuth, &autoClawAutoCheckin,
		&rec.MaxFails, &rec.CooldownSecs, &rec.TimeoutSecs, &created, &updated); err != nil {
		return InstanceRecord{}, err
	}
	rec.AllowPrivateUpstream = allowPrivate != 0
	rec.WorkBuddyAutoCheckin = autoCheckin != 0
	rec.WorkBuddyAutoTravel = autoTravel != 0
	rec.MiniMaxCodeAutoCheckin = mmAutoCheckin != 0
	rec.TraeAutoCheckin = traeAutoCheckin != 0
	rec.LoomyAutoCheckin = loomyAutoCheckin != 0
	rec.AtomCodeAutoCheckin = atomCodeAutoCheckin != 0
	rec.AutoClawAutoCheckin = autoClawAutoCheckin != 0
	if lastCheckin != "" {
		parsedDay, err := time.ParseInLocation(checkinDayLayout, lastCheckin, chinaLocation())
		if err != nil {
			return InstanceRecord{}, fmt.Errorf("invalid MiniMax Code check-in date %q: %w", lastCheckin, err)
		}
		rec.MiniMaxCodeLastCheckinDate = parsedDay
	}
	if traeLastCheckin != "" {
		parsedDay, err := time.ParseInLocation(checkinDayLayout, traeLastCheckin, chinaLocation())
		if err != nil {
			return InstanceRecord{}, fmt.Errorf("invalid Trae check-in date %q: %w", traeLastCheckin, err)
		}
		rec.TraeLastCheckinDate = parsedDay
	}
	if atomCodeLastCheckin != "" {
		parsedDay, err := time.ParseInLocation(checkinDayLayout, atomCodeLastCheckin, chinaLocation())
		if err != nil {
			return InstanceRecord{}, fmt.Errorf("invalid AtomCode check-in date %q: %w", atomCodeLastCheckin, err)
		}
		rec.AtomCodeLastCheckinDate = parsedDay
	}
	if endpoints != "" {
		if err := json.Unmarshal([]byte(endpoints), &rec.Endpoints); err != nil {
			return InstanceRecord{}, fmt.Errorf("instance %q: bad endpoints: %w", rec.Name, err)
		}
	}
	if models != "" {
		if err := json.Unmarshal([]byte(models), &rec.Models); err != nil {
			return InstanceRecord{}, fmt.Errorf("instance %q: bad models: %w", rec.Name, err)
		}
	}
	if statuses != "" {
		if err := json.Unmarshal([]byte(statuses), &rec.FailoverStatuses); err != nil {
			return InstanceRecord{}, fmt.Errorf("instance %q: bad failover statuses: %w", rec.Name, err)
		}
	}
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	return rec, nil
}

// CreateInstance stores an instance and returns the stored record.
func (s *Store) CreateInstance(spec InstanceSpec) (*InstanceRecord, error) {
	endpointsJSON, err := json.Marshal(spec.Endpoints)
	if err != nil {
		return nil, err
	}
	if spec.Endpoints == nil {
		endpointsJSON = []byte("[]")
	}
	modelsJSON, err := json.Marshal(spec.Models)
	if err != nil {
		return nil, err
	}
	if spec.Models == nil {
		modelsJSON = []byte("[]")
	}
	statusesJSON, err := json.Marshal(spec.FailoverStatuses)
	if err != nil {
		return nil, fmt.Errorf("instance %q: marshal failover statuses: %w", spec.Name, err)
	}
	if spec.FailoverStatuses == nil {
		statusesJSON = []byte("[]")
	}
	now := nowStamp()
	res, err := s.db.Exec(`INSERT INTO instances(name, preset, key_enc, quota_cred_enc, endpoints_json,
		models_json, allow_private, session_header, failover_statuses_json, proxy_url_enc, magpie_web_enc,
		workbuddy_auth_enc, workbuddy_device_token_enc, workbuddy_auto_checkin, workbuddy_auto_travel,
		minimax_code_auth_enc, minimax_code_auto_checkin, minimax_code_last_checkin_date, trae_auth_enc, trae_auto_checkin,
		trae_last_checkin_date, loomy_auth_enc, loomy_auto_checkin, atomcode_auth_enc, atomcode_auto_checkin,
		atomcode_last_checkin_date, autoclaw_auth_enc, autoclaw_auto_checkin, max_fails, cooldown_secs, timeout_secs, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		spec.Name, spec.Preset, spec.EncryptedKey, spec.EncryptedQuotaCredential, string(endpointsJSON),
		string(modelsJSON), boolInt(spec.AllowPrivateUpstream), spec.SessionHeader, string(statusesJSON),
		spec.EncryptedProxyURL, spec.EncryptedMagpieWeb, spec.EncryptedWorkBuddyAuth, spec.EncryptedWorkBuddyDeviceToken,
		boolInt(spec.WorkBuddyAutoCheckin), boolInt(spec.WorkBuddyAutoTravel),
		spec.EncryptedMiniMaxCodeAuth, boolInt(spec.MiniMaxCodeAutoCheckin), formatCheckinDay(spec.MiniMaxCodeLastCheckinDate),
		spec.EncryptedTraeAuth, boolInt(spec.TraeAutoCheckin), formatCheckinDay(spec.TraeLastCheckinDate),
		spec.EncryptedLoomyAuth, boolInt(spec.LoomyAutoCheckin),
		spec.EncryptedAtomCodeAuth, boolInt(spec.AtomCodeAutoCheckin), formatCheckinDay(spec.AtomCodeLastCheckinDate),
		spec.EncryptedAutoClawAuth, boolInt(spec.AutoClawAutoCheckin),
		spec.MaxFails, spec.CooldownSecs, spec.TimeoutSecs, now, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &InstanceRecord{ID: id, InstanceSpec: spec, CreatedAt: nowTime(now), UpdatedAt: nowTime(now)}, nil
}

// UpdateInstance replaces the stored form of one instance.
func (s *Store) UpdateInstance(id int64, spec InstanceSpec) error {
	endpointsJSON, err := json.Marshal(spec.Endpoints)
	if err != nil {
		return err
	}
	if spec.Endpoints == nil {
		endpointsJSON = []byte("[]")
	}
	modelsJSON, err := json.Marshal(spec.Models)
	if err != nil {
		return err
	}
	if spec.Models == nil {
		modelsJSON = []byte("[]")
	}
	statusesJSON, err := json.Marshal(spec.FailoverStatuses)
	if err != nil {
		return fmt.Errorf("instance %q: marshal failover statuses: %w", spec.Name, err)
	}
	if spec.FailoverStatuses == nil {
		statusesJSON = []byte("[]")
	}
	res, err := s.db.Exec(`UPDATE instances SET name=?, preset=?, key_enc=?, quota_cred_enc=?, endpoints_json=?,
		models_json=?, allow_private=?, session_header=?, failover_statuses_json=?, proxy_url_enc=?, magpie_web_enc=?,
		workbuddy_auth_enc=?, workbuddy_device_token_enc=?, workbuddy_auto_checkin=?, workbuddy_auto_travel=?,
		minimax_code_auth_enc=?, minimax_code_auto_checkin=?, minimax_code_last_checkin_date=?, trae_auth_enc=?, trae_auto_checkin=?,
		trae_last_checkin_date=?, loomy_auth_enc=?, loomy_auto_checkin=?, atomcode_auth_enc=?, atomcode_auto_checkin=?,
		atomcode_last_checkin_date=?, autoclaw_auth_enc=?, autoclaw_auto_checkin=?, max_fails=?, cooldown_secs=?, timeout_secs=?, updated_at=? WHERE id=?`,
		spec.Name, spec.Preset, spec.EncryptedKey, spec.EncryptedQuotaCredential, string(endpointsJSON),
		string(modelsJSON), boolInt(spec.AllowPrivateUpstream), spec.SessionHeader, string(statusesJSON),
		spec.EncryptedProxyURL, spec.EncryptedMagpieWeb, spec.EncryptedWorkBuddyAuth, spec.EncryptedWorkBuddyDeviceToken,
		boolInt(spec.WorkBuddyAutoCheckin), boolInt(spec.WorkBuddyAutoTravel),
		spec.EncryptedMiniMaxCodeAuth, boolInt(spec.MiniMaxCodeAutoCheckin), formatCheckinDay(spec.MiniMaxCodeLastCheckinDate),
		spec.EncryptedTraeAuth, boolInt(spec.TraeAutoCheckin), formatCheckinDay(spec.TraeLastCheckinDate),
		spec.EncryptedLoomyAuth, boolInt(spec.LoomyAutoCheckin),
		spec.EncryptedAtomCodeAuth, boolInt(spec.AtomCodeAutoCheckin), formatCheckinDay(spec.AtomCodeLastCheckinDate),
		spec.EncryptedAutoClawAuth, boolInt(spec.AutoClawAutoCheckin),
		spec.MaxFails, spec.CooldownSecs, spec.TimeoutSecs, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read updated instance count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceWorkBuddyAuth replaces the encrypted WorkBuddy login session of
// one instance. An empty encrypted value clears the stored session.
func (s *Store) SetInstanceWorkBuddyAuth(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET workbuddy_auth_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update WorkBuddy auth for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read WorkBuddy auth update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceLoomyAuth replaces the encrypted Loomy account pool of one
// instance. An empty encrypted value clears the stored pool.
func (s *Store) SetInstanceLoomyAuth(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET loomy_auth_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update Loomy auth for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read Loomy auth update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceAutoClawAuth replaces the encrypted AutoClaw CN account pool of
// one instance. An empty encrypted value clears the stored pool.
func (s *Store) SetInstanceAutoClawAuth(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET autoclaw_auth_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update AutoClaw auth for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read AutoClaw auth update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceWorkBuddyDeviceToken replaces the encrypted WorkBuddy
// X-Device-Token acquisition config of one instance.
func (s *Store) SetInstanceWorkBuddyDeviceToken(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET workbuddy_device_token_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update WorkBuddy device token config for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read WorkBuddy device token update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// checkinDayLayout is the calendar day layout of the stored check-in date.
const checkinDayLayout = "2006-01-02"

// chinaLocation returns the timezone the check-in day is counted in.
func chinaLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// formatCheckinDay renders a check-in time as its China-time calendar day.
// The zero time is stored as an empty string.
func formatCheckinDay(day time.Time) string {
	if day.IsZero() {
		return ""
	}
	return day.In(chinaLocation()).Format(checkinDayLayout)
}

// SetInstanceMiniMaxCodeAuth replaces the encrypted MiniMax Code OAuth login
// session of one instance. An empty encrypted value clears the stored session.
func (s *Store) SetInstanceMiniMaxCodeAuth(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET minimax_code_auth_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update MiniMax Code auth for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read MiniMax Code auth update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceMiniMaxCodeLastCheckinDate records the China-time day of the
// last successful MiniMax Code check-in of one instance.
func (s *Store) SetInstanceMiniMaxCodeLastCheckinDate(id int64, day time.Time) error {
	res, err := s.db.Exec(`UPDATE instances SET minimax_code_last_checkin_date=?, updated_at=? WHERE id=?`,
		formatCheckinDay(day), nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update MiniMax Code check-in date for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read MiniMax Code check-in update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceTraeAuth replaces the encrypted Trae CN login session of one instance.
func (s *Store) SetInstanceTraeAuth(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET trae_auth_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update Trae auth for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read Trae auth update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceTraeLastCheckinDate records the China-time day of the last
// completed or ineligible Trae CN check-in of one instance.
func (s *Store) SetInstanceTraeLastCheckinDate(id int64, day time.Time) error {
	res, err := s.db.Exec(`UPDATE instances SET trae_last_checkin_date=?, updated_at=? WHERE id=?`,
		formatCheckinDay(day), nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update Trae check-in date for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read Trae check-in update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceAtomCodeAuth replaces the encrypted AtomCode account pool of one instance.
func (s *Store) SetInstanceAtomCodeAuth(id int64, encrypted string) error {
	res, err := s.db.Exec(`UPDATE instances SET atomcode_auth_enc=?, updated_at=? WHERE id=?`,
		encrypted, nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update AtomCode auth for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read AtomCode auth update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstanceAtomCodeLastCheckinDate records the China-time day of the last
// completed or settled AtomCode check-in of one instance.
func (s *Store) SetInstanceAtomCodeLastCheckinDate(id int64, day time.Time) error {
	res, err := s.db.Exec(`UPDATE instances SET atomcode_last_checkin_date=?, updated_at=? WHERE id=?`,
		formatCheckinDay(day), nowStamp(), id)
	if err != nil {
		return fmt.Errorf("update AtomCode check-in date for instance %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read AtomCode check-in update count for %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteInstance removes an instance. An instance that still serves a model is
// refused, because a model without candidates cannot be routed.
func (s *Store) DeleteInstance(id int64) error {
	var used int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM model_instances WHERE instance_id = ?`, id).Scan(&used)
	if err != nil {
		return err
	}
	if used > 0 {
		return fmt.Errorf("instance is still used by %d model(s); remove it from those models first", used)
	}
	res, err := s.db.Exec(`DELETE FROM instances WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CountModels() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM models`).Scan(&n)
	return n, err
}

func (s *Store) ListModelRecords() ([]ModelRecord, error) {
	rows, err := s.db.Query(`SELECT m.id, m.name, m.strategy, m.metadata_json, m.created_at, m.updated_at,
		i.name, mi.upstream, mi.priority, mi.windows_json
		FROM models m
		LEFT JOIN model_instances mi ON mi.model_id = m.id
		LEFT JOIN instances i ON i.id = mi.instance_id
		ORDER BY m.id, mi.priority, i.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelRecord
	for rows.Next() {
		var (
			rec      ModelRecord
			created  string
			updated  string
			metadata string
			instName sql.NullString
			upstream sql.NullString
			priority sql.NullInt64
			windows  sql.NullString
		)
		if err := rows.Scan(&rec.ID, &rec.Name, &rec.Strategy, &metadata, &created, &updated,
			&instName, &upstream, &priority, &windows); err != nil {
			return nil, err
		}
		if metadata != "" && metadata != "{}" {
			if err := json.Unmarshal([]byte(metadata), &rec.Metadata); err != nil {
				return nil, fmt.Errorf("model %q: bad metadata: %w", rec.Name, err)
			}
			rec.Metadata.Normalize()
		}
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		if instName.Valid {
			spec := ModelInstanceSpec{
				Instance: instName.String,
				Upstream: upstream.String,
				Priority: int(priority.Int64),
			}
			if windows.Valid && windows.String != "" {
				if err := json.Unmarshal([]byte(windows.String), &spec.Windows); err != nil {
					return nil, fmt.Errorf("model %q: instance %q: bad windows: %w",
						rec.Name, instName.String, err)
				}
			}
			rec.Instances = append(rec.Instances, spec)
		}
		// The join produces one row per candidate, so the rows of one model
		// are folded into a single record.
		if len(out) > 0 && out[len(out)-1].ID == rec.ID {
			out[len(out)-1].Instances = append(out[len(out)-1].Instances, rec.Instances...)
			continue
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateModel stores a model together with its candidate list.
func (s *Store) CreateModel(spec ModelSpec) (*ModelRecord, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := nowStamp()
	metadataJSON, err := marshalMetadata(spec.Metadata)
	if err != nil {
		return nil, err
	}
	res, err := tx.Exec(`INSERT INTO models(name, strategy, metadata_json, created_at, updated_at)
		VALUES(?,?,?,?,?)`, spec.Name, spec.Strategy, metadataJSON, now, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if err := replaceModelInstances(tx, id, spec.Instances); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ModelRecord{ID: id, ModelSpec: spec, CreatedAt: nowTime(now), UpdatedAt: nowTime(now)}, nil
}

// UpdateModel replaces the stored form of one model, including its candidate
// list.
func (s *Store) UpdateModel(id int64, spec ModelSpec) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	metadataJSON, err := marshalMetadata(spec.Metadata)
	if err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE models SET name=?, strategy=?, metadata_json=?, updated_at=? WHERE id=?`,
		spec.Name, spec.Strategy, metadataJSON, nowStamp(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := replaceModelInstances(tx, id, spec.Instances); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteModel removes a model and its candidate list.
func (s *Store) DeleteModel(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM model_instances WHERE model_id = ?`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM models WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// replaceModelInstances rewrites the candidate list of one model.
func replaceModelInstances(tx *sql.Tx, modelID int64, instances []ModelInstanceSpec) error {
	if _, err := tx.Exec(`DELETE FROM model_instances WHERE model_id = ?`, modelID); err != nil {
		return err
	}
	for _, mi := range instances {
		var instanceID int64
		err := tx.QueryRow(`SELECT id FROM instances WHERE name = ?`, mi.Instance).Scan(&instanceID)
		if err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("instance %q does not exist", mi.Instance)
			}
			return err
		}
		windowsJSON, err := json.Marshal(mi.Windows)
		if err != nil {
			return fmt.Errorf("instance %q: marshal windows: %w", mi.Instance, err)
		}
		if mi.Windows == nil {
			windowsJSON = []byte("[]")
		}
		if _, err := tx.Exec(`INSERT INTO model_instances(model_id, instance_id, upstream, priority, windows_json)
			VALUES(?,?,?,?,?)`, modelID, instanceID, mi.Upstream, mi.Priority, string(windowsJSON)); err != nil {
			return fmt.Errorf("instance %q: store candidate: %w", mi.Instance, err)
		}
	}
	return nil
}

// Topology reads the whole upstream topology and decrypts the upstream keys.
func (s *Store) Topology(box *secret.Box) ([]config.Instance, []config.Model, error) {
	records, err := s.ListInstanceRecords()
	if err != nil {
		return nil, nil, err
	}
	instances := make([]config.Instance, 0, len(records))
	for _, rec := range records {
		key := ""
		var apiKeys []string
		var accountCredentials []config.AccountCredential
		if rec.EncryptedKey != "" {
			plain, err := box.Decrypt(rec.EncryptedKey)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt upstream key: %w", rec.Name, err)
			}
			key = plain
		}
		if rec.EncryptedWorkBuddyAuth != "" {
			plain, err := box.Decrypt(rec.EncryptedWorkBuddyAuth)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt WorkBuddy auth: %w", rec.Name, err)
			}
			accounts, err := workbuddy.DecodeStoredAccounts(plain)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: decode WorkBuddy auth: %w", rec.Name, err)
			}
			for _, auth := range accounts {
				if auth.AccessToken != "" {
					apiKeys = append(apiKeys, auth.AccessToken)
					var creditsExpire time.Time
					if auth.Credits != nil && auth.Credits.EarliestExpiry != "" {
						if parsed, parseErr := time.Parse(time.RFC3339, auth.Credits.EarliestExpiry); parseErr == nil {
							creditsExpire = parsed
						}
					}
					accountCredentials = append(accountCredentials, config.AccountCredential{
						Token:              auth.AccessToken,
						UID:                auth.Account.UID,
						EnterpriseID:       auth.Account.EnterpriseID,
						Domain:             auth.Domain,
						DeviceID:           auth.DeviceID,
						DeviceName:         auth.DeviceName,
						DeviceTokenProfile: auth.DeviceTokenProfile,
						ProxyURL:           auth.ProxyURL,
						SessionDead:        auth.SessionDead,
						CreditsExpireAt:    creditsExpire,
					})
				}
			}
			if len(apiKeys) > 0 {
				key = apiKeys[0]
			}
		}
		if rec.EncryptedLoomyAuth != "" {
			plain, err := box.Decrypt(rec.EncryptedLoomyAuth)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt Loomy auth: %w", rec.Name, err)
			}
			accounts, err := loomy.DecodeStoredAccounts(plain)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: decode Loomy auth: %w", rec.Name, err)
			}
			for _, acct := range accounts {
				if acct.Session == "" {
					continue
				}
				apiKeys = append(apiKeys, acct.Session)
				var creditsExpire time.Time
				if acct.Points != nil {
					creditsExpire = acct.Points.ExpiringAt()
				}
				deviceID := acct.DeviceID
				if deviceID == "" {
					deviceID = loomy.DeviceID(acct.UID)
				}
				accountCredentials = append(accountCredentials, config.AccountCredential{
					Token:           acct.Session,
					UID:             acct.UID,
					DeviceID:        deviceID,
					ProxyURL:        acct.ProxyURL,
					SessionDead:     acct.SessionDead,
					CreditsExpireAt: creditsExpire,
				})
			}
			if key == "" && len(apiKeys) > 0 {
				key = apiKeys[0]
			}
		}
		if rec.EncryptedAtomCodeAuth != "" {
			plain, err := box.Decrypt(rec.EncryptedAtomCodeAuth)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt AtomCode auth: %w", rec.Name, err)
			}
			pool, err := atomcode.DecodePool([]byte(plain))
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: decode AtomCode auth: %w", rec.Name, err)
			}
			for _, acct := range pool.ActiveAccounts() {
				apiKeys = append(apiKeys, acct.AccessToken)
				accountCredentials = append(accountCredentials, config.AccountCredential{
					Token:       acct.AccessToken,
					UID:         acct.UID,
					DeviceID:    acct.EnsureSessionID(),
					ProxyURL:    acct.ProxyURL,
					SessionDead: acct.Status == "expired",
				})
			}
		}
		if rec.EncryptedAutoClawAuth != "" {
			plain, err := box.Decrypt(rec.EncryptedAutoClawAuth)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt AutoClaw auth: %w", rec.Name, err)
			}
			accounts, err := autoclaw.DecodeStoredAccounts([]byte(plain))
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: decode AutoClaw auth: %w", rec.Name, err)
			}
			for _, acct := range accounts {
				tok := autoclaw.BareToken(acct.AccessToken)
				if tok == "" {
					continue
				}
				apiKeys = append(apiKeys, tok)
				var creditsExpire time.Time
				if acct.Wallets != nil && acct.Wallets.ExpiringAt != "" {
					if t, err := time.Parse(time.RFC3339, acct.Wallets.ExpiringAt); err == nil {
						creditsExpire = t
					}
				}
				accountCredentials = append(accountCredentials, config.AccountCredential{
					Token:           tok,
					UID:             acct.AccountKey(),
					DeviceID:        acct.DeviceID,
					ProxyURL:        acct.ProxyURL,
					SessionDead:     acct.SessionDead,
					CreditsExpireAt: creditsExpire,
				})
			}
			if key == "" && len(apiKeys) > 0 {
				key = apiKeys[0]
			}
		}
		if rec.EncryptedMiniMaxCodeAuth != "" {
			plain, err := box.Decrypt(rec.EncryptedMiniMaxCodeAuth)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt MiniMax Code auth: %w", rec.Name, err)
			}
			accounts, err := minimaxcode.DecodeStoredAccounts(plain)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: decode MiniMax Code auth: %w", rec.Name, err)
			}
			for _, auth := range accounts {
				tok := strings.TrimSpace(auth.AccessToken)
				if tok == "" {
					continue
				}
				var creditsExpire time.Time
				if auth.Credits != nil && auth.Credits.RunsOutAt != "" {
					if parsed, parseErr := time.Parse(time.RFC3339, auth.Credits.RunsOutAt); parseErr == nil {
						creditsExpire = parsed
					}
				}
				if !auth.SessionDead {
					apiKeys = append(apiKeys, tok)
				}
				accountCredentials = append(accountCredentials, config.AccountCredential{
					Token:           tok,
					ProxyURL:        auth.ProxyURL,
					SessionDead:     auth.SessionDead,
					CreditsExpireAt: creditsExpire,
				})
			}
			if len(apiKeys) > 0 {
				key = apiKeys[0]
			}
		}
		credential, err := decryptQuotaCredential(box, rec.EncryptedQuotaCredential)
		if err != nil {
			return nil, nil, fmt.Errorf("instance %q: cannot decrypt quota credential: %w", rec.Name, err)
		}
		proxyURL := ""
		if rec.EncryptedProxyURL != "" {
			plain, err := box.Decrypt(rec.EncryptedProxyURL)
			if err != nil {
				return nil, nil, fmt.Errorf("instance %q: cannot decrypt proxy URL: %w", rec.Name, err)
			}
			proxyURL = plain
		}
		magpieWeb, err := decryptMagpieWeb(box, rec.EncryptedMagpieWeb)
		if err != nil {
			return nil, nil, fmt.Errorf("instance %q: cannot decrypt magpie web: %w", rec.Name, err)
		}
		instances = append(instances, config.Instance{
			Name:                 rec.Name,
			Preset:               rec.Preset,
			APIKey:               key,
			APIKeys:              apiKeys,
			Accounts:             accountCredentials,
			QuotaCredential:      credential,
			Endpoints:            rec.Endpoints,
			Models:               rec.Models,
			MaxFails:             rec.MaxFails,
			CooldownSecs:         rec.CooldownSecs,
			TimeoutSecs:          rec.TimeoutSecs,
			AllowPrivateUpstream: rec.AllowPrivateUpstream,
			SessionHeader:        sessionHeaderFor(rec),
			FailoverStatuses:     rec.FailoverStatuses,
			ProxyURL:             proxyURL,
			MagpieWeb:            magpieWeb,
		})
	}

	modelRecords, err := s.ListModelRecords()
	if err != nil {
		return nil, nil, err
	}
	models := make([]config.Model, 0, len(modelRecords))
	for _, rec := range modelRecords {
		m := config.Model{
			Name:     rec.Name,
			Strategy: rec.Strategy,
			Metadata: rec.Metadata,
		}
		for _, mi := range rec.Instances {
			m.Instances = append(m.Instances, config.ModelInstance{
				Name:     mi.Instance,
				Upstream: mi.Upstream,
				Priority: mi.Priority,
				Windows:  mi.Windows,
			})
		}
		models = append(models, m)
	}
	return instances, models, nil
}

// ImportTopology seeds the database from config.yaml on first start.
func (s *Store) ImportTopology(instances []config.Instance, models []config.Model, box *secret.Box) error {
	for _, inst := range instances {
		encrypted := ""
		if inst.APIKey != "" {
			enc, err := box.Encrypt(inst.APIKey)
			if err != nil {
				return err
			}
			encrypted = enc
		}
		encryptedCredential, err := encryptQuotaCredential(box, inst.QuotaCredential)
		if err != nil {
			return fmt.Errorf("instance %q: encrypt quota credential: %w", inst.Name, err)
		}
		encryptedProxyURL := ""
		if inst.ProxyURL != "" {
			enc, err := box.Encrypt(inst.ProxyURL)
			if err != nil {
				return fmt.Errorf("instance %q: encrypt proxy URL: %w", inst.Name, err)
			}
			encryptedProxyURL = enc
		}
		encryptedMagpieWeb, err := encryptMagpieWeb(box, inst.MagpieWeb)
		if err != nil {
			return fmt.Errorf("instance %q: encrypt magpie web: %w", inst.Name, err)
		}
		spec := InstanceSpec{
			Name:                     inst.Name,
			Preset:                   inst.Preset,
			EncryptedKey:             encrypted,
			EncryptedQuotaCredential: encryptedCredential,
			Endpoints:                inst.Endpoints,
			Models:                   inst.Models,
			MaxFails:                 inst.MaxFails,
			CooldownSecs:             inst.CooldownSecs,
			TimeoutSecs:              inst.TimeoutSecs,
			AllowPrivateUpstream:     inst.AllowPrivateUpstream,
			SessionHeader:            inst.SessionHeader,
			FailoverStatuses:         inst.FailoverStatuses,
			EncryptedProxyURL:        encryptedProxyURL,
			EncryptedMagpieWeb:       encryptedMagpieWeb,
		}
		if _, err := s.CreateInstance(spec); err != nil {
			if isUniqueViolation(err) {
				continue
			}
			return err
		}
	}
	for _, m := range models {
		spec := ModelSpec{
			Name:     m.Name,
			Strategy: m.Strategy,
			Metadata: m.Metadata,
		}
		for _, mi := range m.Instances {
			spec.Instances = append(spec.Instances, ModelInstanceSpec{
				Instance: mi.Name,
				Upstream: mi.Upstream,
				Priority: mi.Priority,
				Windows:  mi.Windows,
			})
		}
		if _, err := s.CreateModel(spec); err != nil {
			if isUniqueViolation(err) {
				continue
			}
			return err
		}
	}
	return nil
}

func nowTime(stamp string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, stamp)
	return t
}

// marshalMetadata renders the optional metadata for storage. A zero value is
// stored as an empty object so old and new databases look the same.
func marshalMetadata(meta modelmeta.Metadata) (string, error) {
	if meta.IsZero() {
		return "{}", nil
	}
	meta.Normalize()
	raw, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("marshal model metadata: %w", err)
	}
	return string(raw), nil
}

// encryptQuotaCredential encrypts the quota credential of an instance. An
// empty credential is stored as an empty string.
func encryptQuotaCredential(box *secret.Box, cred config.QuotaCredential) (string, error) {
	if cred.Empty() {
		return "", nil
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return "", fmt.Errorf("encode quota credential: %w", err)
	}
	encrypted, err := box.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("encrypt quota credential: %w", err)
	}
	return encrypted, nil
}

// decryptQuotaCredential reads the quota credential of an instance back.
func decryptQuotaCredential(box *secret.Box, encrypted string) (config.QuotaCredential, error) {
	if encrypted == "" {
		return config.QuotaCredential{}, nil
	}
	raw, err := box.Decrypt(encrypted)
	if err != nil {
		return config.QuotaCredential{}, err
	}
	var cred config.QuotaCredential
	if err := json.Unmarshal([]byte(raw), &cred); err != nil {
		return config.QuotaCredential{}, fmt.Errorf("decode quota credential: %w", err)
	}
	return cred, nil
}

// encryptMagpieWeb encrypts the management page configuration of a magpie
// gateway. The key it carries is a secret like the upstream API key, and the
// address is stored with it so one ciphertext describes one destination. An
// empty configuration is stored as an empty string.
func encryptMagpieWeb(box *secret.Box, web config.MagpieWeb) (string, error) {
	if web.Empty() {
		return "", nil
	}
	raw, err := json.Marshal(web)
	if err != nil {
		return "", fmt.Errorf("encode magpie web: %w", err)
	}
	encrypted, err := box.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("encrypt magpie web: %w", err)
	}
	return encrypted, nil
}

// decryptMagpieWeb reads the management page configuration of an instance
// back.
func decryptMagpieWeb(box *secret.Box, encrypted string) (config.MagpieWeb, error) {
	if encrypted == "" {
		return config.MagpieWeb{}, nil
	}
	raw, err := box.Decrypt(encrypted)
	if err != nil {
		return config.MagpieWeb{}, fmt.Errorf("decrypt magpie web: %w", err)
	}
	var web config.MagpieWeb
	if err := json.Unmarshal([]byte(raw), &web); err != nil {
		return config.MagpieWeb{}, fmt.Errorf("decode magpie web: %w", err)
	}
	return web, nil
}

// isUniqueViolation reports whether the error is a unique constraint failure.
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}
