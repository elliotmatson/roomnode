// roomnode settings forms: add and remove rows in table fields (ui.FormTemplates).
// Without it a table still works: one blank row is always shown, and
// clearing a row's fields removes it.
document.querySelectorAll('.rn-rows').forEach(function (box) {
  var add = box.querySelector('[data-rn-add]');
  function wire(tr) {
    var b = tr.querySelector('[data-rn-remove]');
    if (b) b.onclick = function () { tr.remove(); };
  }
  box.querySelectorAll('tbody tr').forEach(wire);
  if (!add) return;
  add.hidden = false;
  // New rows get indexes after every index on the page, so they never
  // collide with (or inherit the saved secrets of) an existing row.
  var next = 0;
  box.querySelectorAll('input,select,textarea').forEach(function (el) {
    var m = /\.(\d+)\.[^.]+$/.exec(el.name);
    if (m) next = Math.max(next, parseInt(m[1], 10) + 1);
  });
  add.onclick = function () {
    var blank = box.querySelector('[data-rn-blank]');
    var n = next++;
    var tr = blank.cloneNode(true);
    tr.removeAttribute('data-rn-blank');
    tr.querySelectorAll('input,select,textarea').forEach(function (el) {
      el.name = el.name.replace(/\.(\d+)\.([^.]+)$/, '.' + n + '.$2');
      el.id = el.id + '-' + n;
      if (el.type === 'checkbox') el.checked = false; else if (el.tagName !== 'SELECT') el.value = '';
    });
    var td = tr.lastElementChild;
    td.innerHTML = '<button type="button" class="secondary small" data-rn-remove>Remove</button>';
    blank.parentNode.insertBefore(tr, blank);
    wire(tr);
  };
});

// Fields shown only for one value of another field (Field.ShowIf).
document.querySelectorAll('[data-show-if]').forEach(function (field) {
  var m = /^([^=]+)=(.*)$/.exec(field.getAttribute('data-show-if'));
  var form = field.closest('form');
  if (!m || !form) return;
  var want = m[2].split('|');
  var ctl = form.elements[m[1]];
  if (!ctl) return;
  function sync() {
    var v = ctl.type === 'checkbox' ? (ctl.checked ? 'on' : '') : ctl.value;
    field.hidden = want.indexOf(v) < 0;
  }
  (ctl.length && !ctl.tagName ? Array.prototype.slice.call(ctl) : [ctl]).forEach(function (c) { c.addEventListener('change', sync); });
  sync();
});
