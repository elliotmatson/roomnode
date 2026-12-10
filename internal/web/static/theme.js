// Runs before the page draws, so a chosen light or dark theme doesn't
// flash the other one. Without a choice the system's setting is used.
try {
  var t = localStorage.getItem('rn-theme');
  if (t === 'light' || t === 'dark') document.documentElement.setAttribute('data-theme', t);
} catch (e) {}
