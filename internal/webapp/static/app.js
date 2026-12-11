// The webapp's only script so far. Loaded in <head> so the color mode is set before paint.
(function () {
  // Follow the OS light/dark setting.
  var dark = window.matchMedia('(prefers-color-scheme: dark)');
  function applyTheme() {
    document.documentElement.setAttribute('data-bs-theme', dark.matches ? 'dark' : 'light');
  }
  applyTheme();
  dark.addEventListener('change', applyTheme);

  // Tell the server the browser's timezone, so times render in local time.
  document.addEventListener('DOMContentLoaded', function () {
    var tz;
    try { tz = Intl.DateTimeFormat().resolvedOptions().timeZone; } catch (e) { return; }
    if (!tz) return;

    // Login form: send it along with the credentials.
    var field = document.querySelector('input[name="tz"]');
    if (field) field.value = tz;

    // Logged-in page: update the session if the timezone changed (e.g. travel),
    // then reload so times are shown correctly.
    var current = document.body.dataset.tz;
    if (current !== undefined && current !== tz) {
      fetch('/session/tz', {
        method: 'POST',
        headers: {'Content-Type': 'application/x-www-form-urlencoded'},
        body: 'tz=' + encodeURIComponent(tz)
      }).then(function (r) { if (r.ok) location.reload(); });
    }
  });
})();
