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

// Chips: typing a value and pressing Add (or Enter) makes it a chip.
// Without this, what's typed in the box is saved with the form.
document.querySelectorAll('.rn-chips').forEach(function (box) {
  var input = box.querySelector('[data-rn-chip-input]');
  var add = box.querySelector('[data-rn-chip-add]');
  if (!input || !add) return;
  add.hidden = false;
  function addChip() {
    input.value.split(/[\s,]+/).forEach(function (v) {
      if (!v) return;
      var have = Array.prototype.find.call(box.querySelectorAll('.rn-chip input'), function (c) { return c.value === v; });
      if (have) { have.checked = true; have.dispatchEvent(new Event('change', { bubbles: true })); return; }
      var label = document.createElement('label'); label.className = 'rn-chip';
      var cb = document.createElement('input'); cb.type = 'checkbox'; cb.name = input.name; cb.value = v; cb.checked = true;
      var span = document.createElement('span'); span.textContent = v;
      label.appendChild(cb); label.appendChild(span);
      box.insertBefore(label, input.parentNode);
      cb.dispatchEvent(new Event('change', { bubbles: true }));
    });
    input.value = '';
  }
  add.onclick = addChip;
  input.addEventListener('keydown', function (e) {
    if (e.key === 'Enter') { e.preventDefault(); addChip(); }
  });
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

// Colour choices of picture fields (inline styles are blocked by the
// pages' Content-Security-Policy; setting them from script is not).
document.querySelectorAll('[data-swatch]').forEach(function (el) {
  var c = el.getAttribute('data-swatch');
  if (/^#[0-9A-Fa-f]{3,8}$/.test(c)) el.style.background = c;
});

// Unsaved changes (as on the uNode): a settings form remembers what it
// loaded with; changed fields get a warn edge, the save bar shows
// "● Unsaved changes" and Revert, and leaving the page asks first.
// data-no-unsaved opts out a form that does something rather than holding
// settings (logging in, changing the password): there's nothing to revert,
// and a password manager filling it in isn't a change.
(function () {
  var forms = Array.prototype.filter.call(document.querySelectorAll('form'), function (f) {
    return !f.hasAttribute('data-no-unsaved') && f.querySelector('.rn-field') && f.querySelector('button[type=submit]');
  });
  if (!forms.length) return;
  function ctrls(f) {
    return Array.prototype.filter.call(f.elements, function (c) {
      return c.name && c.type !== 'hidden' && c.type !== 'file' && c.type !== 'submit' && c.type !== 'button';
    });
  }
  function val(c) { return c.type === 'checkbox' || c.type === 'radio' ? c.checked : c.value; }
  var submitting = false;
  forms.forEach(function (f) {
    var orig = new Map();
    ctrls(f).forEach(function (c) { orig.set(c, val(c)); });
    var btn = f.querySelector('button[type=submit]');
    var revert = document.createElement('button');
    revert.type = 'button'; revert.className = 'secondary rn-revert'; revert.textContent = 'Revert'; revert.hidden = true;
    var note = document.createElement('span');
    note.className = 'rn-unsaved'; note.textContent = '● Unsaved changes'; note.hidden = true;
    btn.after(revert, note);
    function check() {
      var n = 0;
      ctrls(f).forEach(function (c) {
        // A control added after load (an uploaded picture) counts as a change.
        var ch = orig.has(c) ? val(c) !== orig.get(c) : (c.type === 'radio' ? c.checked : true);
        if (c.type === 'radio') {
          var thumb = c.nextElementSibling;
          if (thumb) thumb.classList.toggle('rn-changed', ch && c.checked);
        } else {
          c.classList.toggle('rn-changed', ch);
        }
        if (ch) n++;
      });
      f.classList.toggle('rn-dirty', n > 0);
      revert.hidden = note.hidden = n === 0;
      if (n > 0) { var saved = f.querySelector('.rn-pill.ok[role=status]'); if (saved) saved.remove(); }
    }
    f.addEventListener('input', check);
    f.addEventListener('change', check);
    revert.addEventListener('click', function () {
      ctrls(f).forEach(function (c) {
        if (!orig.has(c)) { if (c.type === 'radio') c.checked = false; return; }
        if (c.type === 'checkbox' || c.type === 'radio') c.checked = orig.get(c); else c.value = orig.get(c);
        c.dispatchEvent(new Event('change', { bubbles: true }));
      });
      check();
    });
    f.addEventListener('submit', function () { submitting = true; });
  });
  window.addEventListener('beforeunload', function (e) {
    if (!submitting && document.querySelector('form.rn-dirty')) { e.preventDefault(); e.returnValue = ''; }
  });
})();
