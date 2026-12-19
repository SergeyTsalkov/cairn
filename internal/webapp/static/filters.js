// Log Filters form. Without this script the form has spare blank rows, and
// clearing a pattern removes a filter. This adds buttons for both, keeps
// "Applies to" up to date as intakes are ticked, and shows Test results
// without reloading the page. Nothing is saved until the form is.
(function () {
  var form = document.getElementById('filters-form');
  var template = document.getElementById('new-filter');
  var add = document.getElementById('add-filter');
  if (!form || !template || !add) return;
  var body = form.querySelector('tbody');
  var count = form.elements.rows;

  // "All intakes" covers the others, so they can't be ticked alongside it.
  function showScope(row) {
    var all = row.querySelector('[data-all]');
    var names = [];
    row.querySelectorAll('.filter-scope input:not([data-all])').forEach(function (box) {
      box.disabled = all.checked;
      if (box.checked) names.push(box.parentNode.querySelector('span').textContent);
    });
    row.querySelector('.filter-scope summary').textContent =
      all.checked ? 'All intakes' : names.join(', ') || 'No intakes';
  }

  function setUp(row) {
    row.querySelector('.filter-remove').hidden = false;
    showScope(row);
  }

  function addRow() {
    var row = template.content.firstElementChild.cloneNode(true);
    row.querySelectorAll('[name]').forEach(function (el) {
      el.name = el.name.replace(/NEW$/, count.value);
    });
    row.querySelector('.filter-test').value = count.value;
    count.value = Number(count.value) + 1;
    body.appendChild(row);
    setUp(row);
    return row;
  }

  // A filter's test result is the row after it.
  function clearResult(row) {
    row.testing = null; // ignore a test still running
    row.querySelector('.filter-test').disabled = false;
    var next = row.nextElementSibling;
    if (next && next.classList.contains('filter-result')) next.remove();
  }

  function test(row) {
    var button = row.querySelector('.filter-test');
    var data = new URLSearchParams(new FormData(form));
    data.set('test', button.value);
    data.set('part', '1');
    clearResult(row);
    var run = row.testing = {};
    button.disabled = true;
    var result = document.createElement('tr');
    result.className = 'filter-result';
    var cell = result.insertCell();
    cell.colSpan = 4;
    cell.setAttribute('role', 'status');
    row.after(result);
    cell.textContent = 'Checking the last 24 hours…';
    fetch('/settings/filters/test', { method: 'POST', body: data }).then(function (r) {
      if (!r.ok || r.redirected) throw new Error('status ' + r.status);
      return r.text();
    }).then(function (html) {
      if (row.testing === run) cell.innerHTML = html;
    }).catch(function () {
      if (row.testing === run) cell.textContent = "The test didn't work. Try again, or reload the page if you've been logged out.";
    }).then(function () {
      if (row.testing === run) button.disabled = false;
    });
  }

  body.querySelectorAll('[data-blank]').forEach(function (row) { row.remove(); });
  form.querySelector('[data-noscript]').remove();
  body.querySelectorAll('tr:not(.filter-result)').forEach(setUp);
  if (!body.children.length) addRow();

  add.hidden = false;
  add.addEventListener('click', function () { addRow().querySelector('input').focus(); });
  body.addEventListener('click', function (e) {
    var x = e.target.closest('.filter-remove');
    if (x) {
      clearResult(x.closest('tr'));
      x.closest('tr').remove();
    }
    var t = e.target.closest('.filter-test');
    if (t) {
      e.preventDefault();
      test(t.closest('tr'));
    }
  });
  // A result is out of date once its filter changes.
  body.addEventListener('input', function (e) {
    if (!/^active/.test(e.target.name)) clearResult(e.target.closest('tr'));
  });
  body.addEventListener('change', function (e) {
    if (e.target.closest('.filter-scope')) showScope(e.target.closest('tr'));
  });
})();
