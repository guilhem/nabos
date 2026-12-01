'use strict';
(() => {
  const report = document.getElementById('diagnostic-report');
  if (!report) return;
  const copy = document.getElementById('diagnostic-copy');
  const copyStatus = document.getElementById('diagnostic-copy-status');
  let latest = report.value;
  copy.hidden = !latest;

  function showReport(text) {
    if (typeof text !== 'string' || !text) return;
    latest = text;
    copy.hidden = false;
    if (document.activeElement !== report && report.value !== latest) report.value = latest;
  }
  report.addEventListener('blur', () => { report.value = latest; });
  document.addEventListener('nabos:diagnostic', event => showReport(event.detail));
  copy.addEventListener('click', async () => {
    if (navigator.clipboard) {
      try {
        await navigator.clipboard.writeText(latest);
        copyStatus.textContent = 'Diagnostic copié.';
        return;
      } catch (_) {
        // The browser may deny clipboard access even on HTTPS.
      }
    }
    report.value = latest;
    report.focus();
    report.select();
    copyStatus.textContent = 'Texte sélectionné. Copiez-le avec la commande de votre appareil.';
  });

  const presence = document.getElementById('setup-presence');
  if (!presence) return;
  const messages = {
    inactive: 'Rechargez la page pour préparer la confirmation.',
    waiting: 'En attente d’un appui sur la tête.',
    confirmed: 'Appui reçu, vous pouvez valider.',
    expired: 'Confirmation expirée. Appuyez de nouveau sur la tête.',
    network_changed: 'La connexion a changé. Rouvrez cette page, puis appuyez de nouveau.',
    unavailable: 'Impossible de vérifier l’appui pour le moment.'
  };
  function showPresence(state) {
    const message = messages[state] || messages.unavailable;
    if (presence.textContent !== message) presence.textContent = message;
  }
  showPresence(presence.dataset.presence);

  async function poll() {
    if (!document.hidden) {
      const request = new AbortController();
      const timeout = setTimeout(() => request.abort(), 5000);
      try {
        const response = await fetch(presence.dataset.endpoint, {cache: 'no-store', signal: request.signal});
        if (response.redirected || (!response.ok && response.status !== 503)) throw new Error('unreachable');
        const data = await response.json();
        showPresence(response.ok ? data.presence : 'unavailable');
        showReport(data.diagnostic);
      } catch (_) {
        showPresence('unavailable');
      } finally {
        clearTimeout(timeout);
      }
    }
    setTimeout(poll, 3000);
  }
  setTimeout(poll, 3000);
})();
