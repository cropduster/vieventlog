package main

// circulation_boost.go — "Zirkulation 30 Min" for Vitocal 200-S
//
// The Viessmann API exposes no direct on/off command for the DHW circulation pump
// (heating.dhw.pumps.circulation has an empty commands map). The only ad-hoc control
// path is a temporary overlay on heating.dhw.pumps.circulation.schedule via setSchedule.
//
// Safety design:
//   - The original weekly schedule is read fresh and persisted to a state file
//     BEFORE any write, so a crash between write and restore still allows recovery.
//   - The boost window is merged into today's entries respecting the device
//     constraints (resolution 10 min, maxEntries 4, no overlaps).
//   - A restore timer re-applies the original schedule after window end + 2 min buffer.
//   - On app start (initCirculationBoost) an unfinished boost is restored immediately
//     if overdue, or re-armed if still running. Shutdown attempts a synchronous restore.
//   - Restore is verified by reading the schedule back; failures retry every 5 min
//     (12 attempts) and end in status "restore_failed" with loud logging.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	circulationScheduleFeature = "heating.dhw.pumps.circulation.schedule"
	boostRestoreBuffer         = 2 * time.Minute
	boostRestoreMaxAttempts    = 12
	boostRestoreRetryDelay     = 5 * time.Minute
	boostAPIDailyBudget        = 1400 // Viessmann limit is 1450/24h; keep headroom
)

type boostDeviceIDs struct {
	AccountID      string `json:"accountId"`
	InstallationID string `json:"installationId"`
	GatewaySerial  string `json:"gatewaySerial"`
	DeviceID       string `json:"deviceId"`
}

type BoostState struct {
	Device      boostDeviceIDs             `json:"device"`
	Original    map[string][]ScheduleEntry `json:"original"`
	Boosted     map[string][]ScheduleEntry `json:"boosted"`
	WindowStart time.Time                  `json:"windowStart"`
	WindowEnd   time.Time                  `json:"windowEnd"`
	StartedAt   time.Time                  `json:"startedAt"`
	Status      string                     `json:"status"` // boosted | restoring | restored | restore_failed
	Attempts    int                        `json:"attempts"`
	LastError   string                     `json:"lastError,omitempty"`
}

var (
	boostMu      sync.Mutex
	boostCurrent *BoostState
)

func boostStateFilePath() string {
	dir := os.Getenv("VICARE_CONFIG_DIR")
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "circulation_boost_state.json")
}

func persistBoostStateLocked(state *BoostState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(boostStateFilePath(), data, 0600); err != nil {
		return err
	}
	boostCurrent = state
	return nil
}

func loadBoostState() *BoostState {
	data, err := os.ReadFile(boostStateFilePath())
	if err != nil {
		return nil
	}
	var state BoostState
	if err := json.Unmarshal(data, &state); err != nil {
		log.Printf("CIRCULATION BOOST: state file unreadable (%v) — ignoring", err)
		return nil
	}
	return &state
}

// boostActive reports whether a boost is still pending restore.
func boostActive(s *BoostState) bool {
	return s != nil && (s.Status == "boosted" || s.Status == "restoring")
}

// ---------- schedule math ----------

var boostDayNames = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

func boostDayKey(t time.Time) string {
	// Go: Sunday=0 … Saturday=6 -> mon..sun
	return boostDayNames[(int(t.Weekday())+6)%7]
}

func boostHHMMToMinutes(s string) (int, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("bad time %q", s)
	}
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil {
		return 0, fmt.Errorf("bad time %q", s)
	}
	if h < 0 || h > 24 || m < 0 || m > 59 || (h == 24 && m != 0) {
		return 0, fmt.Errorf("bad time %q", s)
	}
	return h*60 + m, nil
}

func boostMinutesToHHMM(min int) string {
	if min >= 1440 {
		return "24:00"
	}
	return fmt.Sprintf("%02d:%02d", min/60, min%60)
}

type boostInterval struct {
	start int // minutes from 00:00
	end   int // exclusive, may be 1440
	mode  string
}

// boostMergeIntervals sorts and merges overlapping/touching intervals.
// The boostMode wins over modes of merged-away entries.
func boostMergeIntervals(in []boostInterval, boostMode string) []boostInterval {
	sort.Slice(in, func(i, j int) bool { return in[i].start < in[j].start })
	var out []boostInterval
	for _, cur := range in {
		if cur.end <= cur.start {
			continue
		}
		if n := len(out); n > 0 && cur.start <= out[n-1].end {
			if cur.end > out[n-1].end {
				out[n-1].end = cur.end
			}
			if cur.mode == boostMode {
				out[n-1].mode = boostMode
			}
			continue
		}
		out = append(out, cur)
	}
	return out
}

func boostEntriesToIntervals(entries []ScheduleEntry) []boostInterval {
	out := []boostInterval{}
	for _, e := range entries {
		s, err1 := boostHHMMToMinutes(e.Start)
		en, err2 := boostHHMMToMinutes(e.End)
		if err1 != nil || err2 != nil {
			continue
		}
		mode := e.Mode
		if mode == "" {
			mode = "on"
		}
		out = append(out, boostInterval{start: s, end: en, mode: mode})
	}
	return out
}

func deepCopySchedule(in map[string][]ScheduleEntry) map[string][]ScheduleEntry {
	data, _ := json.Marshal(in)
	out := map[string][]ScheduleEntry{}
	_ = json.Unmarshal(data, &out)
	for _, d := range boostDayNames {
		if _, ok := out[d]; !ok {
			out[d] = []ScheduleEntry{}
		}
	}
	return out
}

func canonicalSchedule(s map[string][]ScheduleEntry) string {
	data, _ := json.Marshal(s)
	return string(data)
}

// ---------- Viessmann API ----------

func boostSetSchedule(ids boostDeviceIDs, accessToken string, schedule map[string][]ScheduleEntry) error {
	// Die Viessmann-API lehnt leere Tage ab ("Entry 'sat' is empty.") — leere
	// Wochentage werden komplett weggelassen, das ist die von der API erwartete Form.
	clean := make(map[string][]ScheduleEntry, len(schedule))
	for day, entries := range schedule {
		if len(entries) > 0 {
			clean[day] = entries
		}
	}
	url := fmt.Sprintf("https://api.viessmann-climatesolutions.com/iot/v2/features/installations/%s/gateways/%s/devices/%s/features/%s/commands/setSchedule",
		ids.InstallationID, ids.GatewaySerial, ids.DeviceID, circulationScheduleFeature)
	jsonBody, err := json.Marshal(map[string]interface{}{"newSchedule": clean})
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	httpReq, err := NewRequest(http.MethodPost, url, bytes.NewReader(jsonBody))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("Viessmann API status %d: %s", resp.StatusCode, string(body))
	}
	trackAPICall()
	// force feature cache refresh
	featuresCacheMutex.Lock()
	delete(featuresCache, fmt.Sprintf("%s:%s:%s", ids.InstallationID, ids.GatewaySerial, ids.DeviceID))
	featuresCacheMutex.Unlock()
	return nil
}

func boostFetchSchedule(ids boostDeviceIDs, accessToken string) (*ScheduleInfo, error) {
	features, err := fetchFeaturesWithCustomCache(ids.InstallationID, ids.GatewaySerial, ids.DeviceID, accessToken, 0)
	if err != nil {
		return nil, fmt.Errorf("features fetch failed: %w", err)
	}
	info, ok := features.Schedules[circulationScheduleFeature]
	if !ok {
		return nil, fmt.Errorf("feature %s not present on device", circulationScheduleFeature)
	}
	return &info, nil
}

// ---------- handlers ----------

func boostWriteJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// resolveBoostDevice picks the heating device: explicit request ids win, otherwise
// the single registered heating device is used.
func resolveBoostDevice(req boostDeviceIDs) (boostDeviceIDs, error) {
	if req.AccountID != "" && req.InstallationID != "" && req.GatewaySerial != "" && req.DeviceID != "" {
		return req, nil
	}
	devs := heatingDevices()
	if len(devs) == 0 {
		return req, fmt.Errorf("kein Heizgeraet gefunden (Account nicht eingeloggt?)")
	}
	if len(devs) > 1 {
		log.Printf("CIRCULATION BOOST: %d heating devices found, using first (%s / %s)", len(devs), devs[0].InstallationName, devs[0].ModelID)
	}
	d := devs[0]
	return boostDeviceIDs{AccountID: d.AccountID, InstallationID: d.InstallationID, GatewaySerial: d.GatewaySerial, DeviceID: d.DeviceID}, nil
}

// circulationBoostHandler handles POST /api/circulation/boost {"minutes":30}
func circulationBoostHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		boostWriteJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "Method not allowed"})
		return
	}
	var req struct {
		Minutes int `json:"minutes"`
		boostDeviceIDs
	}
	_ = json.NewDecoder(r.Body).Decode(&req) // body optional
	if req.Minutes <= 0 {
		req.Minutes = 30
	}
	if req.Minutes > 720 {
		boostWriteJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "max. 720 Minuten"})
		return
	}

	boostMu.Lock()
	defer boostMu.Unlock()
	if boostActive(boostCurrent) {
		boostWriteJSON(w, http.StatusConflict, map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Boost laeuft bereits bis %s — erst stoppen oder warten", boostCurrent.WindowEnd.Format("15:04")),
		})
		return
	}

	ids, err := resolveBoostDevice(req.boostDeviceIDs)
	if err != nil {
		boostWriteJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	token, exists := getValidAccountToken(ids.AccountID)
	if !exists {
		boostWriteJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "Account nicht authentifiziert"})
		return
	}
	if _, calls24h := getAPIUsage(); calls24h > boostAPIDailyBudget {
		boostWriteJSON(w, http.StatusTooManyRequests, map[string]interface{}{"success": false, "error": fmt.Sprintf("API-Budget fast aufgebraucht (%d/24h)", calls24h)})
		return
	}

	info, err := boostFetchSchedule(ids, token.AccessToken)
	if err != nil {
		boostWriteJSON(w, http.StatusBadGateway, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	if !info.Writable {
		boostWriteJSON(w, http.StatusForbidden, map[string]interface{}{"success": false, "error": "setSchedule ist auf diesem Geraet nicht ausfuehrbar (isExecutable=false)"})
		return
	}

	constraints := info.Constraints
	if constraints == nil {
		constraints = &ScheduleConstraints{Resolution: 10, MaxEntries: 4, DefaultMode: "on"}
	}
	res := constraints.Resolution
	if res <= 0 {
		res = 10
	}
	maxEntries := constraints.MaxEntries
	if maxEntries <= 0 {
		maxEntries = 4
	}
	// Boost-Modus: "on" bevorzugen; DefaultMode des Geraets kann "off" sein und
	// faellt dann unter die Modes-Einschraenkung (ViGes-Validierung).
	boostMode := "on"
	if len(constraints.Modes) > 0 {
		boostMode = constraints.Modes[0]
		for _, m := range constraints.Modes {
			if m == "on" {
				boostMode = "on"
				break
			}
		}
	}

	now := time.Now()
	startMin := now.Hour()*60 + now.Minute()
	startMin = (startMin / res) * res // floor to resolution grid
	endMin := startMin + req.Minutes
	if endMin > 1440 {
		endMin = 1440 // clamp at midnight; window may be shorter than requested
	}
	if endMin-startMin < res {
		boostWriteJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "Fenster vor Mitternacht zu klein — spaeter erneut versuchen"})
		return
	}
	today := boostDayKey(now)

	original := deepCopySchedule(info.Entries)
	intervals := boostEntriesToIntervals(original[today])
	intervals = append(intervals, boostInterval{start: startMin, end: endMin, mode: boostMode})
	merged := boostMergeIntervals(intervals, boostMode)
	if len(merged) > maxEntries {
		boostWriteJSON(w, http.StatusConflict, map[string]interface{}{"success": false,
			"error": fmt.Sprintf("Heutige Zeitplaene + Boost-Fenster = %d Eintraege, Geraet erlaubt max. %d", len(merged), maxEntries)})
		return
	}
	newDay := make([]ScheduleEntry, 0, len(merged))
	for i, iv := range merged {
		newDay = append(newDay, ScheduleEntry{Start: boostMinutesToHHMM(iv.start), End: boostMinutesToHHMM(iv.end), Mode: iv.mode, Position: i + 1})
	}

	boosted := deepCopySchedule(original)
	boosted[today] = newDay
	boosted, err = normalizeSchedule(boosted, constraints)
	if err != nil {
		boostWriteJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": "Vorab-Validierung fehlgeschlagen: " + err.Error()})
		return
	}

	windowStart := time.Date(now.Year(), now.Month(), now.Day(), 0, startMin, 0, 0, now.Location())
	windowEnd := time.Date(now.Year(), now.Month(), now.Day(), 0, endMin, 0, 0, now.Location())

	state := &BoostState{
		Device:      ids,
		Original:    original,
		Boosted:     boosted,
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
		StartedAt:   now,
		Status:      "boosted",
	}
	// Persist BEFORE writing to the device (crash between the two is recoverable).
	if err := persistBoostStateLocked(state); err != nil {
		boostWriteJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": "state file: " + err.Error()})
		return
	}

	if err := boostSetSchedule(ids, token.AccessToken, boosted); err != nil {
		boostCurrent = nil
		os.Remove(boostStateFilePath())
		log.Printf("CIRCULATION BOOST: write FAILED, nothing changed on device: %v", err)
		boostWriteJSON(w, http.StatusBadGateway, map[string]interface{}{"success": false, "error": "Schreibversuch fehlgeschlagen, Anlage unveraendert: " + err.Error()})
		return
	}

	log.Printf("CIRCULATION BOOST: schedule %s -> %s (%s) written for device %s; restore scheduled for %s",
		boostMinutesToHHMM(startMin), boostMinutesToHHMM(endMin), boostMode, ids.DeviceID, windowEnd.Add(boostRestoreBuffer).Format("15:04"))

	go boostRestoreTimer(state)

	boostWriteJSON(w, http.StatusOK, map[string]interface{}{
		"success":   true,
		"start":     boostMinutesToHHMM(startMin),
		"end":       boostMinutesToHHMM(endMin),
		"windowEnd": windowEnd.Format(time.RFC3339),
		"restoreAt": windowEnd.Add(boostRestoreBuffer).Format("15:04"),
	})
}

// circulationStopHandler handles POST /api/circulation/stop — immediate restore.
func circulationStopHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		boostWriteJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "Method not allowed"})
		return
	}
	boostMu.Lock()
	state := boostCurrent
	if state == nil {
		state = loadBoostState()
	}
	// Stop erlaubt auch den erneuten Versuch nach restore_failed
	if state == nil || state.Status == "restored" {
		boostMu.Unlock()
		boostWriteJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": "Kein aktiver Boost — Zeitplan unveraendert"})
		return
	}
	boostMu.Unlock()
	ok := boostDoRestore(state, 2, 60*time.Second, 4)
	boostMu.Lock()
	final := boostCurrent
	boostMu.Unlock()
	status := "idle"
	if final != nil {
		status = final.Status
	}
	if ok {
		status = "idle" // restored state maps to idle for the UI
	}
	boostWriteJSON(w, http.StatusOK, map[string]interface{}{"success": ok, "status": status,
		"message": map[bool]string{true: "Originaler Zeitplan wiederhergestellt", false: "Wiederherstellung fehlgeschlagen — erneut versuchen oder manuell in der ViCare-App pruefen"}[ok]})
}

// circulationStatusHandler handles GET /api/circulation/status
func circulationStatusHandler(w http.ResponseWriter, r *http.Request) {
	boostMu.Lock()
	state := boostCurrent
	if state == nil {
		state = loadBoostState()
	}
	boostMu.Unlock()
	if state == nil || state.Status == "restored" {
		boostWriteJSON(w, http.StatusOK, map[string]interface{}{"status": "idle"})
		return
	}
	// liefert auch restore_failed — die UI muss das von "idle" unterscheiden koennen
	boostWriteJSON(w, http.StatusOK, map[string]interface{}{
		"status":    state.Status,
		"windowEnd": state.WindowEnd.Format(time.RFC3339),
		"attempts":  state.Attempts,
		"lastError": state.LastError,
	})
}

// ---------- restore machinery ----------

func boostRestoreTimer(state *BoostState) {
	wait := time.Until(state.WindowEnd.Add(boostRestoreBuffer))
	if wait < 0 {
		wait = 0
	}
	log.Printf("CIRCULATION BOOST: restore timer armed for %s", time.Now().Add(wait).Format("15:04"))
	time.Sleep(wait)
	boostMu.Lock()
	if !boostActive(state) {
		boostMu.Unlock()
		return // already restored via stop
	}
	boostMu.Unlock()
	boostDoRestore(state, boostRestoreMaxAttempts, boostRestoreRetryDelay, 4)
}

// boostVerify liest den Zeitplan mehrfach verzögert zurück, bis er dem Original
// entspricht. Die Viessmann-Cloud übernimmt geschriebene Zeitpläne mit ca. 20-90 s
// Verzögerung; ein sofortiger Read liefert noch den alten Stand (live beobachtet).
func boostVerify(state *BoostState, accessToken string, reads int) error {
	var lastErr error
	for rb := 1; rb <= reads; rb++ {
		time.Sleep(time.Duration(rb) * 15 * time.Second) // 15s, 30s, 45s, 60s kumuliert
		info, ferr := boostFetchSchedule(state.Device, accessToken)
		if ferr != nil {
			lastErr = fmt.Errorf("verify fetch failed: %w", ferr)
			continue
		}
		want, werr := normalizeSchedule(deepCopySchedule(state.Original), info.Constraints)
		got, gerr := normalizeSchedule(deepCopySchedule(info.Entries), info.Constraints)
		if werr != nil || gerr != nil {
			lastErr = fmt.Errorf("verify normalize failed: want=%v got=%v", werr, gerr)
			continue
		}
		if canonicalSchedule(want) == canonicalSchedule(got) {
			return nil
		}
		lastErr = fmt.Errorf("read-back mismatch (want %s, got %s)", canonicalSchedule(want), canonicalSchedule(got))
		log.Printf("CIRCULATION BOOST: verify read %d/%d still stale, waiting…", rb, reads)
	}
	return lastErr
}

// boostDoRestore re-applies the original schedule and verifies it by delayed read-back.
func boostDoRestore(state *BoostState, maxAttempts int, retryDelay time.Duration, verifyReads int) bool {
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		boostMu.Lock()
		state.Status = "restoring"
		state.Attempts = attempt
		_ = persistBoostStateLocked(state)
		boostMu.Unlock()

		token, exists := getValidAccountToken(state.Device.AccountID)
		var err error
		if !exists {
			err = fmt.Errorf("account token not available")
		} else if err = boostSetSchedule(state.Device, token.AccessToken, state.Original); err == nil {
			err = boostVerify(state, token.AccessToken, verifyReads)
		}

		if err == nil {
			boostMu.Lock()
			state.Status = "restored"
			state.Attempts = attempt
			state.LastError = ""
			_ = persistBoostStateLocked(state)
			boostMu.Unlock()
			log.Printf("CIRCULATION BOOST: original schedule restored and VERIFIED (attempt %d)", attempt)
			return true
		}

		boostMu.Lock()
		state.LastError = err.Error()
		state.Status = "boosted"
		_ = persistBoostStateLocked(state)
		boostMu.Unlock()
		log.Printf("CIRCULATION BOOST: restore attempt %d/%d failed: %v", attempt, maxAttempts, err)

		if attempt < maxAttempts {
			time.Sleep(retryDelay)
		}
	}
	boostMu.Lock()
	state.Status = "restore_failed"
	_ = persistBoostStateLocked(state)
	boostMu.Unlock()
	log.Printf("CIRCULATION BOOST ERROR: restore FAILED after %d attempts — BITTE ZEITPLAN MANUELL IN VICARE PRUEFEN (%s)", maxAttempts, state.LastError)
	return false
}

// initCirculationBoost re-arms or completes an unfinished boost after app restart.
func initCirculationBoost() {
	state := loadBoostState()
	if state == nil || state.Status == "restored" {
		return
	}
	boostMu.Lock()
	boostCurrent = state
	boostMu.Unlock()
	if time.Now().After(state.WindowEnd.Add(boostRestoreBuffer)) {
		log.Printf("CIRCULATION BOOST: unfinished boost (status=%s) from %s — restoring now", state.Status, state.StartedAt.Format("02.01 15:04"))
		go boostDoRestore(state, boostRestoreMaxAttempts, boostRestoreRetryDelay, 4)
	} else {
		log.Printf("CIRCULATION BOOST: unfinished boost found — restore re-armed for %s", state.WindowEnd.Add(boostRestoreBuffer).Format("15:04"))
		go boostRestoreTimer(state)
	}
}

// shutdownCirculationBoost makes one synchronous restore attempt on app shutdown.
func shutdownCirculationBoost() {
	boostMu.Lock()
	state := boostCurrent
	boostMu.Unlock()
	if !boostActive(state) {
		return
	}
	log.Printf("CIRCULATION BOOST: shutdown with active boost — attempting immediate restore")
	// 1 Lese-Verifikation nach 15 s; bleibt sie aus, holt initCirculationBoost sie beim
	// naechsten Start mit voller Verifikationskette nach.
	if !boostDoRestore(state, 1, time.Second, 1) {
		log.Printf("CIRCULATION BOOST: shutdown restore incomplete — next app start will retry automatically")
	}
}
