// Log Filters form. Without this script the form has spare blank rows, and
// clearing a pattern removes a filter. This adds buttons for both, and keeps
// "Applies to" up to date as intakes are ticked. Nothing is saved until the
// form is.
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
    count.value = Number(count.value) + 1;
    body.appendChild(row);
    setUp(row);
    return row;
  }

  body.querySelectorAll('[data-blank]').forEach(function (row) { row.remove(); });
  form.querySelector('[data-noscript]').remove();
  body.querySelectorAll('tr').forEach(setUp);
  if (!body.children.length) addRow();

  add.hidden = false;
  add.addEventListener('click', function () { addRow().querySelector('input').focus(); });
  body.addEventListener('click', function (e) {
    var x = e.target.closest('.filter-remove');
    if (x) x.closest('tr').remove();
  });
  body.addEventListener('change', function (e) {
    if (e.target.closest('.filter-scope')) showScope(e.target.closest('tr'));
  });
})();
