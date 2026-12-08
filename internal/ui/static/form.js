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
  add.onclick = function () {
    var blank = box.querySelector('[data-rn-blank]');
    var n = box.querySelectorAll('tbody tr').length + 1000;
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
