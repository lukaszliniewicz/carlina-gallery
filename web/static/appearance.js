// Runs before the page is painted, so that a chosen appearance does not flash up in the other one.
try {
  const chosen = localStorage.getItem('appearance');
  if (chosen === 'light' || chosen === 'dark') {
    document.documentElement.dataset.theme = chosen;
    for (const bar of document.querySelectorAll('meta[name="theme-color"]')) bar.media = bar.media.includes(chosen) ? 'all' : 'not all';
  }
} catch {
  // Without storage the gallery follows the system.
}
