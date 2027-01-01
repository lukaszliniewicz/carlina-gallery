// Runs before the page is painted, so that nothing flashes up in another colour or width than somebody has chosen.
try {
  const chosen = localStorage.getItem('appearance');
  if (chosen === 'light' || chosen === 'dark') {
    document.documentElement.dataset.theme = chosen;
    for (const bar of document.querySelectorAll('meta[name="theme-color"]')) bar.media = bar.media.includes(chosen) ? 'all' : 'not all';
  }
  if (localStorage.getItem('side') === 'narrow') document.documentElement.dataset.side = 'narrow';
} catch {
  // Without storage the gallery follows the system.
}
