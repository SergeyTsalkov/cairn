// Tell the server the browser's timezone, so times render in local time.
(function () {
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
})();

// Pop-up menus (<details class="pop">): close when clicking elsewhere or
// pressing Escape.
(function () {
  function closePops(except) {
    document.querySelectorAll('details.pop[open]').forEach(function (d) {
      if (d !== except) d.removeAttribute('open');
    });
  }
  document.addEventListener('click', function (e) {
    closePops(e.target.closest('details.pop'));
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') closePops(null);
  });
})();

// Forms with data-confirm ask first (e.g. deleting). Without the script they
// submit directly.
document.addEventListener('submit', function (e) {
  var msg = e.target.dataset && e.target.dataset.confirm;
  if (msg && !window.confirm(msg)) e.preventDefault();
});
