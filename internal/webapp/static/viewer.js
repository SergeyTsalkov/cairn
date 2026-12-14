// Event viewer. Everything works without this script, with ordinary paging
// links and a "Latest" link; the script adds loading more events in place as
// you scroll, and live updates when showing the latest events.
(function () {
  var stream = document.getElementById('stream');
  var toggle = document.getElementById('live-toggle');

  // The most events kept in the page. Past this, events are dropped from the
  // far end and replaced by a link, so nothing becomes unreachable.
  var MAX_EVENTS = 10000;

  if (!stream) return;

  function atBottom() {
    return stream.scrollHeight - stream.scrollTop - stream.clientHeight < 40;
  }

  // Start at the newest event, at the bottom, like a terminal. After paging to
  // newer events without the script, start at the top, where the last page ended.
  if (!new URLSearchParams(location.search).has('after')) {
    stream.scrollTop = stream.scrollHeight;
  }

  // A paging link like the server's, for after trimming.
  function pagerLink(dir, cursor) {
    var u = new URL(location.href);
    ['before', 'after', 'frag'].forEach(function (k) { u.searchParams.delete(k); });
    u.searchParams.set(dir === 'older' ? 'before' : 'after', cursor);
    var a = document.createElement('a');
    a.className = 'stream-more';
    a.dataset.pager = dir;
    a.href = u.pathname + u.search;
    a.innerHTML = dir === 'older'
      ? '<i class="bi bi-chevron-up"></i> Older events'
      : '<i class="bi bi-chevron-down"></i> Newer events';
    return a;
  }

  // Keep the page under MAX_EVENTS by dropping from one end. Returns whether
  // anything was dropped.
  function trim(end) {
    var evs = stream.querySelectorAll('.ev');
    var extra = evs.length - MAX_EVENTS;
    if (extra <= 0) return false;
    if (end === 'newer') {
      // Below the view: no scroll correction needed.
      for (var i = evs.length - extra; i < evs.length; i++) evs[i].remove();
      var old = stream.querySelector('a[data-pager="newer"]');
      if (old) old.remove();
      var last = evs[evs.length - extra - 1];
      last.after(pagerLink('newer', last.dataset.cursor));
    } else {
      // Above the view: keep the distance from the bottom so nothing moves.
      var fromBottom = stream.scrollHeight - stream.scrollTop;
      stream.querySelectorAll('a[data-pager="older"], .stream-edge').forEach(function (el) { el.remove(); });
      for (var j = 0; j < extra; j++) evs[j].remove();
      var first = evs[extra];
      first.before(pagerLink('older', first.dataset.cursor));
      stream.scrollTop = stream.scrollHeight - fromBottom;
    }
    return true;
  }

  // ---- live updates ----
  var liveURL = stream.dataset.live;
  var source = null; // the EventSource while live
  var lastID = null; // newest event received, to resume from
  var unseen = 0;    // events added below the view
  var pill = document.createElement('button');
  pill.type = 'button';
  pill.className = 'stream-pill';
  pill.hidden = true;
  document.body.appendChild(pill);

  function showPill(text, action) {
    pill.textContent = text;
    pill.onclick = action;
    pill.hidden = false;
  }

  function setToggle(live) {
    if (!toggle) return;
    toggle.querySelector('i').className = 'bi ' + (live ? 'bi-pause-circle' : 'bi-play-circle');
    toggle.querySelector('span').textContent = live ? 'Pause' : 'Live';
    toggle.title = live ? 'Pause live updates' : 'Show new events as they arrive';
    toggle.classList.toggle('is-live', live);
    toggle.classList.remove('reconnecting');
  }

  function goLatest() { if (toggle) location.href = toggle.href; }

  function startLive() {
    // Once the newest events have been trimmed away, the bottom of the page
    // isn't the latest any more: start again from the latest.
    if (stream.querySelector('a[data-pager="newer"]')) { goLatest(); return; }
    var u = new URL(liveURL, location.href);
    if (lastID) u.searchParams.set('after', lastID);
    source = new EventSource(u);
    source.addEventListener('events', onEvents);
    source.onopen = function () { if (toggle) toggle.classList.remove('reconnecting'); };
    source.onerror = function () {
      if (!source) return;
      if (source.readyState === EventSource.CLOSED) {
        // Refused, e.g. logged out: the browser won't retry.
        stopLive();
        showPill('Live updates stopped. Click to reload.', function () { location.reload(); });
      } else if (toggle) {
        toggle.classList.add('reconnecting'); // the browser retries by itself
      }
    };
    setToggle(true);
  }

  function stopLive() {
    if (source) { source.close(); source = null; }
    setToggle(false);
  }

  // Tab icon: a dot while new events arrived in a background tab (a
  // preference, on by default). The page gives the icons' versioned URLs.
  // On the Watch page, its own script looks after the icon.
  var favicon = document.getElementById('favicon');
  if (stream.dataset.watch) favicon = null;
  var plainIcon = favicon && favicon.getAttribute('href');
  function markNew() {
    if (favicon && favicon.dataset.new && document.body.dataset.favicon && document.hidden) favicon.href = favicon.dataset.new;
  }
  document.addEventListener('visibilitychange', function () {
    if (favicon && !document.hidden) favicon.href = plainIcon;
  });

  function onEvents(e) {
    lastID = e.lastEventId;
    markNew();
    var follow = atBottom();
    var tpl = document.createElement('template');
    tpl.innerHTML = e.data;
    var n = tpl.content.querySelectorAll('.ev').length;
    var empty = stream.querySelector('.stream-empty');
    if (empty) empty.remove();
    stream.appendChild(tpl.content);
    if (follow) {
      // Following the newest: stay at the bottom, dropping the oldest as needed.
      trim('older');
      stream.scrollTop = stream.scrollHeight;
      return;
    }
    unseen += n;
    if (stream.querySelectorAll('.ev').length > MAX_EVENTS) {
      // Reading further up while lots arrive: rather than drop what's being
      // read, stop here.
      stopLive();
      showPill('Live updates paused: too many new events. Click for the latest.', goLatest);
      return;
    }
    showPill(unseen + ' new event' + (unseen === 1 ? '' : 's') + ' ↓', function () {
      stream.scrollTop = stream.scrollHeight;
    });
  }

  stream.addEventListener('scroll', function () {
    if (unseen && atBottom()) {
      unseen = 0;
      pill.hidden = true;
    }
  });

  if (toggle) {
    if (liveURL) {
      toggle.addEventListener('click', function (e) {
        e.preventDefault();
        pill.hidden = true;
        if (source) stopLive(); else startLive();
      });
      startLive();
    } else {
      // Paged back or jumped in time: the button goes to the latest, which
      // then runs live.
      setToggle(false);
    }
  }

  // ---- loading more events in place ----
  if ('IntersectionObserver' in window) {
    var busy = false;

    // Load when a paging link comes within about a screen of view.
    var observer = new IntersectionObserver(function (entries) {
      entries.forEach(function (e) {
        if (e.isIntersecting && !e.target.dataset.failed) load(e.target);
      });
    }, {root: stream, rootMargin: '800px 0px'});

    // (Re)watch the current links. Observing fires once for a link already in
    // range, which picks up a link that came into range while busy.
    var watch = function () {
      observer.disconnect();
      stream.querySelectorAll('a[data-pager]').forEach(function (a) { observer.observe(a); });
    };

    var load = function (link) {
      if (busy) return;
      busy = true;
      var dir = link.dataset.pager;
      var label = link.innerHTML;
      link.classList.add('loading');
      link.textContent = 'Loading…';

      var u = new URL(link.href);
      u.searchParams.set('frag', '1');
      fetch(u, {credentials: 'same-origin'}).then(function (r) {
        // Logged out meanwhile (redirected to the login page): go there properly.
        if (r.redirected || !r.ok) { location.href = link.href; throw null; }
        return r.text();
      }).then(function (html) {
        var tpl = document.createElement('template');
        tpl.innerHTML = html;
        var chunk = document.createDocumentFragment();
        if (dir === 'older') {
          var head = tpl.content.querySelector('a[data-pager="older"], .stream-edge');
          if (head) chunk.appendChild(head);
          tpl.content.querySelectorAll('.ev').forEach(function (e) { chunk.appendChild(e); });
          // Inserting above the view: keep the distance from the bottom, so the
          // line being read stays put.
          var fromBottom = stream.scrollHeight - stream.scrollTop;
          link.replaceWith(chunk);
          stream.scrollTop = stream.scrollHeight - fromBottom;
          // Dropping the newest ends live updates: the bottom isn't the latest.
          if (trim('newer') && source) stopLive();
        } else {
          tpl.content.querySelectorAll('.ev').forEach(function (e) { chunk.appendChild(e); });
          var tail = tpl.content.querySelector('a[data-pager="newer"]');
          if (tail) chunk.appendChild(tail);
          link.replaceWith(chunk);
          trim('older');
        }
      }).catch(function (err) {
        if (err === null) return; // navigating away
        link.classList.remove('loading');
        link.dataset.failed = '1'; // no automatic retries; a click retries
        link.innerHTML = label + ' <span class="text-warning">(couldn\'t load, click to retry)</span>';
      }).finally(function () {
        busy = false;
        watch();
      });
    };

    // Clicking a paging link loads in place too (unless opening a new tab).
    stream.addEventListener('click', function (e) {
      var a = e.target.closest('a[data-pager]');
      if (!a || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      delete a.dataset.failed;
      load(a);
    });

    watch();
  }

})();
