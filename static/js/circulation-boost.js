// circulation-boost.js — UI für „Zirkulation 30 Min" (Read-only-Fork).
// Spricht mit /api/circulation/{boost,stop,status}. Der Server macht das
// Zeitplan-Overlay mit verpflichtender, verifizierter Wiederherstellung.
(function () {
    const boostBtn = document.getElementById('boost30Btn');
    const stopBtn = document.getElementById('boostStopBtn');
    const statusEl = document.getElementById('boostStatus');
    if (!boostBtn || !stopBtn || !statusEl) return;

    let posting = false;

    async function refresh() {
        if (posting) return;
        try {
            const res = await fetch('/api/circulation/status');
            const s = await res.json();
            if (s.status === 'boosted' || s.status === 'restoring') {
                const end = new Date(s.windowEnd);
                const mins = Math.max(0, Math.round((end - new Date()) / 60000));
                boostBtn.disabled = true;
                stopBtn.disabled = false;
                const label = s.status === 'restoring'
                    ? 'Original-Zeitplan wird wiederhergestellt…'
                    : `Aktiv — Restore in ~${mins} Min (${end.toLocaleTimeString('de-DE', { hour: '2-digit', minute: '2-digit' })})`;
                statusEl.textContent = label + (s.attempts > 1 ? ` | Restore-Versuch ${s.attempts}` : '');
            } else if (s.status === 'restore_failed') {
                boostBtn.disabled = true;
                stopBtn.disabled = false;
                statusEl.textContent = '⚠️ Wiederherstellung fehlgeschlagen! „Jetzt stoppen" erneut versuchen (oder App neu starten — sie versucht es automatisch).';
            } else {
                boostBtn.disabled = false;
                stopBtn.disabled = true;
                statusEl.textContent = 'Bereit — Zeitplan wird nicht verändert';
            }
        } catch (e) { /* Server nicht erreichbar — Anstand lassen */ }
    }

    async function post(url, okMessage) {
        posting = true;
        statusEl.textContent = '…';
        let data = null;
        try {
            const ctrl = new AbortController();
            const t = setTimeout(() => ctrl.abort(), 120000);
            const res = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}', signal: ctrl.signal });
            clearTimeout(t);
            data = await res.json();
        } catch (e) {
            data = { success: false, error: String(e) };
        }
        posting = false;
        if (data && data.success) {
            statusEl.textContent = (data.start)
                ? `Zirkulation aktiv ${data.start}–${data.end} Uhr — Restore um ${data.restoreAt}`
                : (okMessage || 'Fertig');
        } else {
            statusEl.textContent = '⚠️ ' + ((data && (data.error || data.message)) || 'Fehlgeschlagen');
        }
        refresh();
    }

    boostBtn.addEventListener('click', () => {
        if (!confirm('Zirkulationspumpe für 30 Minuten starten?\n\nDer heutige Zeitplan wird temporär ergänzt und danach automatisch wiederhergestellt.')) return;
        post('/api/circulation/boost');
    });
    stopBtn.addEventListener('click', () => post('/api/circulation/stop', 'Original-Zeitplan wiederhergestellt und verifiziert.'));

    refresh();
    setInterval(refresh, 20000);
})();
