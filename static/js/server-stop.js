// server-stop.js — roter "Server beenden"-Knopf (Events- und Dashboard-Seite).
// Löst den sauberen Prozess-Shutdown des ViEventLog-Servers aus (wie Ctrl+C):
// ein aktives Zirkulations-Boost-Fenster wird dabei vorher wiederhergestellt.
(function () {
    const btn = document.getElementById('serverStopBtn');
    if (!btn) return;
    btn.addEventListener('click', async () => {
        if (!confirm('ViEventLog-Server wirklich beenden?\n\nEin aktives Zirkulations-Fenster wird vorher automatisch wiederhergestellt.')) return;
        btn.disabled = true;
        btn.textContent = 'Beende…';
        try {
            const ctrl = new AbortController();
            const t = setTimeout(() => ctrl.abort(), 15000);
            await fetch('/api/shutdown', { method: 'POST', signal: ctrl.signal });
            clearTimeout(t);
            btn.textContent = 'Server beendet';
            document.body.style.opacity = '0.5';
        } catch (e) {
            btn.textContent = 'Beenden fehlgeschlagen';
            btn.disabled = false;
        }
    });
})();
