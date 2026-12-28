// Runs before the page is painted, so that a chosen appearance does not flash up in the other one.
try {
  const chosen = localStorage.getItem('appearance');
  if (chosen === 'light' || chosen === 'dark') document.documentElement.dataset.theme = chosen;
} catch {
  // Without storage the gallery follows the system.
}
