package main

// ReadOnlyGuardMiddleware blocks every device-write endpoint of upstream ViEventLog.
// This fork is intended for a Vitocal 200-S heat pump that must never be reconfigured
// by accident. The ONLY allowed device write is the circulation boost
// (/api/circulation/boost + /api/circulation/stop), which performs a controlled
// schedule overlay with mandatory restore. Local settings (accounts, event archive,
// temperature log) are not touched by the guard.

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
)

// readOnlyBlockedPrefixes are POST path prefixes that this build refuses to execute.
var readOnlyBlockedPrefixes = []string{
	"/api/dhw/",                              // dhw mode set, oneTimeCharge activate/deactivate/setActive
	"/api/heating/",                          // heating circuit mode/temperature set
	"/api/schedule/set",                      // generic schedule writer (boost uses its own endpoint)
	"/api/device-settings/set",               // local device settings DB writer
	"/api/device-settings/delete",            // local device settings DB deleter
	"/api/hybrid-pro-control/set",            // heat pump control mode
	"/api/noise-reduction/",                  // noise reduction active setter
	"/api/fan-ring/",                         // fan ring control
	"/api/smartclimate/trv/temperature/set",  // TRV temperature
	"/api/smartclimate/device/name/set",      // device rename
	"/api/smartclimate/trv/childlock/toggle", // child lock
	"/api/vitovent/operating-mode/set",       // Vitovent mode
	"/api/vitovent/quickmode/toggle",         // Vitovent quick mode
	"/api/rooms/temperature/set",             // room temperature
	"/api/rooms/name/set",                    // room rename
	"/api/test-request",                      // arbitrary API caller (could POST anything)
	"/api/assistant",                         // AI assistant page
	"/api/ai/chat",                           // AI chat endpoint — write tools call handlers IN-PROCESS, guard alone is not enough; additionally forced off in ai_chat.go
	"/api/ai/settings",                       // AI settings incl. allowWrite toggle
	"/api/scripts/run",                       // script runner — device writes in-process via aiCallHandler
	"/api/scripts/save",                      // persisted scripts would create a scheduler-driven write channel
	"/api/scripts/delete",
	"/api/mcp",                               // MCP server (exposes write tools)
	"/mcp",                                   // MCP endpoint (all methods)
}

// readOnlyBlockedMethods are the HTTP methods the guard rejects on blocked prefixes.
var readOnlyBlockedMethods = map[string]bool{http.MethodPost: true, http.MethodPut: true, http.MethodDelete: true, http.MethodPatch: true}

// ReadOnlyGuardMiddleware wraps an http.Handler and rejects device-write requests.
func ReadOnlyGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, prefix := range readOnlyBlockedPrefixes {
			if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix) {
				// /api/mcp and /mcp are blocked for every method, everything else only for writes
				if readOnlyBlockedMethods[r.Method] || r.URL.Path == "/mcp" || r.URL.Path == "/api/mcp" {
					log.Printf("READ-ONLY BUILD: blocked %s %s", r.Method, r.URL.Path)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"success": false,
						"error":   "Read-only-Build: Dieser Endpunkt ist deaktiviert, um die Waermepumpe zu schuetzen. Erlaubt ist nur /api/circulation/boost (mit automatischer Wiederherstellung).",
					})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
