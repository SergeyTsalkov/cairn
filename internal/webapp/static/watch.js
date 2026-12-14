// Watch page. Without this script, everything works with ordinary forms;
// viewer.js adds loading older lines and live updates. This adds: keeping
// the count of new lines in the title, top bar and tab icon up to date, and
// marking seen and dismissing single lines without reloading the page, and,
// if the login chose it, marking new lines seen while the page is in view.
(function () {
  var stream = document.getElementById('stream');
  if (!stream) return;
  var favicon = document.getElementById('favicon');
  var baseTitle = document.title.replace(/^\(\d+\+?\) /, '');

  var badge0 = document.querySelector('.topnav .watch-count');
  var current = badge0 ? parseInt(badge0.textContent, 10) || 0 : 0;

  function show(count) {
    current = count;
    var text = count >= 1000 ? '999+' : String(count);
    document.title = (count ? '(' + text + ') ' : '') + baseTitle;
    if (favicon) favicon.href = count ? favicon.dataset.alert : favicon.dataset.plain;
    var link = document.querySelector('.topnav a[href="/watch"]');
    if (!link) return;
    var badge = link.querySelector('.watch-count');
    if (!count) { if (badge) badge.remove(); return; }
    if (!badge) {
      badge = document.createElement('span');
      badge.className = 'watch-count';
      badge.title = 'New on your Watch page';
      link.append(' ', badge);
    }
    badge.textContent = text;
  }

  // "Mark all seen" and "Dismiss all" go up to the newest line on the page.
  function setUpto(id) {
    document.querySelectorAll('#seen-form input[name="upto"], #dismiss-all-form input[name="upto"]').forEach(function (i) {
      if (Number(id) > Number(i.value)) i.value = id;
    });
  }

  // Live updates end with a note of the count and the newest line.
  new MutationObserver(function () {
    var synced = false;
    stream.querySelectorAll('.watch-sync').forEach(function (el) {
      show(Number(el.dataset.count));
      setUpto(el.dataset.upto);
      el.remove();
      synced = true;
    });
    if (synced) autoSeen();
  }).observe(stream, {childList: true});

  // Marking seen while in view (a preference): up to the newest line on the
  // page, whenever there's something new and the page is the front tab. The
  // lines keep their highlight, so it's still clear which were new.
  var marking = false;
  function autoSeen() {
    var form = document.getElementById('seen-form');
    if (!stream.dataset.autoseen || !form || marking || document.hidden || !current) return;
    marking = true;
    post(form, new FormData(form)).then(function (r) { show(r.count); })
      .catch(function () {})
      .finally(function () { marking = false; });
  }
  document.addEventListener('visibilitychange', autoSeen);

  function post(form, body) {
    return fetch(form.action, {
      method: 'POST',
      credentials: 'same-origin',
      headers: {'Content-Type': 'application/x-www-form-urlencoded', 'X-Requested-With': 'fetch'},
      body: new URLSearchParams(body)
    }).then(function (r) {
      if (!r.ok || r.redirected) throw new Error(String(r.status));
      return r.json();
    });
  }

  document.addEventListener('submit', function (e) {
    if (e.defaultPrevented) return;
    var form = e.target;
    if (form.id === 'seen-form') {
      e.preventDefault();
      var upto = Number(form.elements.upto.value);
      post(form, new FormData(form)).then(function (r) {
        stream.querySelectorAll('.ev.new').forEach(function (ev) {
          if (Number(ev.dataset.id) <= upto) ev.classList.remove('new');
        });
        show(r.count);
      }).catch(function () { form.submit(); });
    } else if (form.id === 'dismiss-form' && e.submitter) {
      e.preventDefault();
      var ev = e.submitter.closest('.ev');
      post(form, {at: e.submitter.value}).then(function (r) {
        if (ev) ev.remove();
        show(r.count);
      }).catch(function () {
        // Fall back to the plain form, which reloads the page.
        var f = document.createElement('form');
        f.method = 'post';
        f.action = form.action;
        var i = document.createElement('input');
        i.type = 'hidden'; i.name = 'at'; i.value = e.submitter.value;
        f.appendChild(i);
        document.body.appendChild(f);
        f.submit();
      });
    }
  });
  autoSeen();
})();
