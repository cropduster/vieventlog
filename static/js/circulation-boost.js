// circulation-boost.js — UI for the "Zirkulation 30 Min" button (read-only fork).
// Talks to /api/circulation/{boost,stop,status}. The server performs a schedule
// overlay with mandatory verified restore; this script only drives and displays it.
(function () {
    const boostBtn = document.getElementById('boost30Btn');
    const stopBtn = document.getElementById('boostStopBtn');
    const statusEl = document.getElementById('boostStatus');
    if (!boostBtn || !stopBtn || !statusEl) return;

    let busy = false;

    async function refresh() {
        if (busy) return;
        try {
            const res = await fetch('/api/circulation/status');
            const s = await res.json();
            if (s.status === 'boosted' || s.status === 'restoring') {
                const end = new Date(s.windowEnd);
                const now = new Date();
                const mins = Math.max(0, Math.round((end - now) / 60000));
                boostBtn.disabled = true;
                stopBtn.disabled = false;
                const label = s.status === 'restoring' ? 'Restauriere Original-Zeitplan…' : `Aktiv — Restore in ~${mins} Min (${end.toLocaleTimeString('de-DE', { hour: '2-digit', minute: '2-digit' })})`;
                statusEl.textContent = label + (s.attempts > 1 ? ` | Restore-Versuch ${s.attempts}` : '');
            } else if (s.status === 'restore_failed') {
                boostBtn.disabled = true;
                stopBtn.disabled = false;
                statusEl.textContent = '⚠️ Wiederherstellung fehlgeschlagen! Jetzt stoppen versuchen oder Zeitplan in ViCare prüfen.';
            } else {
                boostBtn.disabled = false;
                stopBtn.disabled = true;
                statusEl.textContent = 'Bereit — Zeitplan wird nicht verändert';
            }
        } catch (e) {
            /* server not reachable — leave as is */
        }
    }

    async function post(url) {
        busy = true;
        statusEl.textContent = '…';
        try {
            const res = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
            const data = await res.json();
            if (data.success) {
                if (data.start) {
                    statusEl.textContent = `Zirkulation aktiv ${data.start}–${data.end} Uhr — Restore um ${data.restoreAt}`;
                }
            } else {
                statusEl.textContent = '⚠️ ' + (data.error || data.message || 'Fehlgeschlagen');
            }
        } catch (e) {
            statusEl.textContent = '⚠️ Fehler: ' + e;
        }
        busy = false;
        refresh();
    }

    boostBtn.addEventListener('click', () => {
        if (!confirm('Zirkulationspumpe für 30 Minuten starten?\n\nDer heutige Zeitplan wird temporary ergänzt und danach automatisch wiederhergestellt.')) return;
        post('/api/circulation/boost');
    });
    stopBtn.addEventListener('click', () => post('/api/circulation/stop'));

    refresh();
    setInterval(refresh, 20000);
})();
