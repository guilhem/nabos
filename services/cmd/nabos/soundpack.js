// Refresh the catalog card when the asynchronous download finishes.
(async function checkCatalog() {
  const card = document.getElementById('soundpack');
  if (!card || card.dataset.state !== 'downloading') return;
  try {
    const response = await fetch(card.dataset.endpoint, {cache: 'no-store'});
    if (response.ok && (await response.json()).state !== 'downloading') {
      location.reload(); return;
    }
  } catch { /* Retry after a transient network failure. */ }
  setTimeout(checkCatalog, 5000);
})();
