// roomnode device dashboard. Everything here is optional: pages work
// without JavaScript, this only keeps the overview live and adds
// conveniences (show/hide passwords, confirm before restarting).
(function () {
  'use strict';

  // Show/hide buttons on password fields.
  document.querySelectorAll('input[type=password]').forEach(function (input) {
    var wrap = input.parentElement;
    if (!wrap.classList.contains('rn-reveal')) {
      wrap = document.createElement('span');
      wrap.className = 'rn-reveal';
      input.parentNode.insertBefore(wrap, input);
      wrap.appendChild(input);
    }
    var b = document.createElement('button');
    b.type = 'button';
    b.className = 'secondary small';
    b.textContent = 'Show';
    b.setAttribute('aria-label', 'Show password');
    b.onclick = function () {
      var show = input.type === 'password';
      input.type = show ? 'text' : 'password';
      b.textContent = show ? 'Hide' : 'Show';
      b.setAttribute('aria-label', show ? 'Hide password' : 'Show password');
    };
    wrap.appendChild(b);
  });

  // Light/dark switch: remembered in this browser.
  document.querySelectorAll('[data-theme-toggle]').forEach(function (b) {
    b.addEventListener('click', function () {
      var root = document.documentElement;
      var cur = root.getAttribute('data-theme') ||
        (window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
      var next = cur === 'dark' ? 'light' : 'dark';
      root.setAttribute('data-theme', next);
      try { localStorage.setItem('rn-theme', next); } catch (e) {}
    });
  });

  // Confirm dangerous buttons.
  document.querySelectorAll('[data-confirm]').forEach(function (el) {
    el.addEventListener('click', function (e) {
      if (!window.confirm(el.getAttribute('data-confirm'))) e.preventDefault();
    });
  });

  // Forms that turn something off ask first (e.g. Tailscale).
  document.querySelectorAll('form[data-confirm-off]').forEach(function (form) {
    var box = form.querySelector('input[type=checkbox][name=enabled]');
    if (!box) return;
    var was = box.checked;
    form.addEventListener('submit', function (e) {
      if (was && !box.checked && !window.confirm(form.getAttribute('data-confirm-off'))) e.preventDefault();
    });
  });

  // A banner while the device can't be reached.
  var stale = null;
  function setStale(on) {
    if (on && !stale) {
      stale = document.createElement('div');
      stale.className = 'rn-msg warn';
      stale.setAttribute('role', 'status');
      stale.textContent = "Can't reach this device. Trying again…";
      var main = document.querySelector('.rn-main') || document.body;
      main.insertBefore(stale, main.firstChild);
    } else if (!on && stale) {
      stale.remove();
      stale = null;
    }
  }

  // After "Restart the device": wait for it to go away and come back,
  // then open the overview.
  if (/[?&]msg=reboot\b/.test(location.search)) {
    var wentAway = false;
    setInterval(function () {
      fetch('/api/session', { credentials: 'same-origin', cache: 'no-store' })
        .then(function (r) {
          if (!r.ok && r.status !== 401) throw new Error('down');
          setStale(false);
          if (wentAway) location.href = '/';
        })
        .catch(function () { wentAway = true; setStale(true); });
    }, 3000);
  }

  // Live preview: reload the screenshot every few seconds while visible.
  document.querySelectorAll('img[data-refresh]').forEach(function (img) {
    var every = parseInt(img.getAttribute('data-refresh'), 10) || 3000;
    var base = img.getAttribute('src');
    img.addEventListener('error', function () { img.classList.add('rn-preview-off'); });
    img.addEventListener('load', function () { img.classList.remove('rn-preview-off'); });
    setInterval(function () {
      if (document.visibilityState !== 'visible') return;
      var next = new Image();
      next.onload = function () { img.src = next.src; };
      next.onerror = function () { img.classList.add('rn-preview-off'); };
      next.src = base + '?t=' + Date.now();
    }, every);
  });

  // Live overview: poll the JSON and update marked elements.
  var poll = document.querySelector('[data-poll]');
  if (!poll) return;
  var url = poll.getAttribute('data-poll');

  function get(obj, path) {
    return path.split('.').reduce(function (o, k) { return o == null ? undefined : o[k]; }, obj);
  }
  function airplayState(a) {
    if (!a.enabled) return 'Off';
    if (a.code) return 'Waiting for code';
    if (a.connected) return a.client || 'Connected';
    return a.running ? 'Ready' : 'Starting…';
  }
  function setDot(el, cls) {
    el.classList.remove('ok', 'warn', 'bad', 'info');
    if (cls) el.classList.add(cls);
    el.querySelectorAll('.rn-dot').forEach(function (d) { setDot(d, cls); });
  }

  function update(d) {
    var svc = {};
    (d.services || []).forEach(function (s) { svc[s.name] = s; });
    d.svc = {};
    Object.keys(svc).forEach(function (k) { d.svc[k] = svc[k].text; });
    if (d.airplay) d.airplay.state = airplayState(d.airplay);
    if (d.airplay && !d.airplay.client) d.airplay.client = 'the phone';

    document.querySelectorAll('[data-k]').forEach(function (el) {
      var v = get(d, el.getAttribute('data-k'));
      if (v !== undefined && v !== null) el.textContent = v;
    });
    document.querySelectorAll('[data-show]').forEach(function (el) {
      el.hidden = !get(d, el.getAttribute('data-show'));
    });
    document.querySelectorAll('[data-dot]').forEach(function (el) {
      var k = el.getAttribute('data-dot');
      var cls;
      if (k === 'connected') cls = d.connected ? 'ok' : 'warn';
      else if (k.indexOf('svc.') === 0) {
        if (!d.services) return; // light poll: keep the last service dots
        cls = (svc[k.slice(4)] || {}).dot;
      }
      else cls = get(d, k);
      setDot(el, cls || '');
    });
    document.querySelectorAll('[data-source]').forEach(function (el) {
      el.classList.toggle('active', el.getAttribute('data-source') === d.selected);
    });
  }

  var n = 0;
  function tick() {
    if (document.visibilityState !== 'visible') return;
    // Service status runs systemctl; ask for it every 5th poll only.
    var q = (url.indexOf('?') >= 0 || n++ % 5 === 0) ? '' : '?services=0';
    fetch(url + q, { credentials: 'same-origin' })
      .then(function (r) { if (r.status === 401) location.reload(); return r.ok ? r.json() : null; })
      .then(function (d) { setStale(!d); if (d) update(d); })
      .catch(function () { setStale(true); });
  }
  setInterval(tick, 3000);
})();

// Setup: pick this computer's time zone in the time zone list.
(function () {
  var sel = document.querySelector('select[data-detect-tz]');
  if (!sel || sel.value) return;
  var tz = '';
  try { tz = Intl.DateTimeFormat().resolvedOptions().timeZone || ''; } catch (e) { return; }
  for (var i = 0; i < sel.options.length; i++) {
    if (sel.options[i].value === tz) { sel.value = tz; return; }
  }
})();

// Software update: follow the download and install, then the restart.
(function () {
  var job = document.querySelector('[data-update-job]');
  if (!job) return;
  var bar = job.querySelector('[data-update-bar]');
  var text = job.querySelector('[data-update-text]');
  var current = job.getAttribute('data-current');
  var state = job.getAttribute('data-state');
  var following = /[?&]msg=updating\b/.test(location.search) ||
    state === 'downloading' || state === 'installing' || state === 'installed';
  if (!following) return;
  job.hidden = false;
  var wentAway = false;
  function show(pct, msg) {
    bar.className = 'rn-meter-' + Math.max(0, Math.min(100, pct | 0));
    text.textContent = msg;
  }
  setInterval(function () {
    fetch('/api/update', { credentials: 'same-origin', cache: 'no-store' })
      .then(function (r) {
        if (r.status === 401) { location.href = '/login'; return null; }
        if (!r.ok) throw new Error('down');
        return r.json();
      })
      .then(function (d) {
        if (!d) return;
        if (wentAway || d.current !== current) { location.href = '/system/updates'; return; }
        var j = d.job || {};
        if (j.state === 'downloading') show(j.percent, 'Downloading ' + (j.version || 'the update') + '… ' + (j.percent || 0) + '%');
        else if (j.state === 'installing') show(100, 'Installing ' + (j.version || 'the update') + '… this takes a few minutes.');
        else if (j.state === 'installed') show(100, 'Installed. Restarting…');
        else if (j.state === 'failed') location.href = '/system/updates';
      })
      .catch(function () { wentAway = true; show(100, 'Restarting… this page comes back by itself.'); });
  }, 2000);
})();

// Software update from a file: send it as the request body, with progress.
(function () {
  var form = document.querySelector('form[data-update-upload]');
  if (!form) return;
  var status = form.querySelector('[data-upload-status]');
  form.addEventListener('submit', function (e) {
    e.preventDefault();
    var file = form.querySelector('input[type=file]').files[0];
    if (!file) return;
    if (!window.confirm('Install ' + file.name + '? The device restarts into it.')) return;
    var btn = form.querySelector('button');
    btn.disabled = true;
    var xhr = new XMLHttpRequest();
    xhr.open('PUT', '/system/update/bundle');
    xhr.setRequestHeader('X-CSRF-Token', form.getAttribute('data-csrf'));
    xhr.setRequestHeader('Content-Type', 'application/octet-stream');
    xhr.upload.onprogress = function (ev) {
      if (ev.lengthComputable) status.textContent = 'Uploading… ' + Math.round(ev.loaded * 100 / ev.total) + '%';
    };
    xhr.onload = function () {
      if (xhr.status === 200) {
        try { location.href = JSON.parse(xhr.responseText).next; } catch (err) { location.reload(); }
      } else {
        btn.disabled = false;
        status.textContent = xhr.responseText || 'The upload failed.';
      }
    };
    xhr.onerror = function () { btn.disabled = false; status.textContent = 'The upload failed. Try again.'; };
    xhr.send(file);
  });
})();

// Upload a picture next to a picture choice, then pick it.
(function () {
  document.querySelectorAll('input[data-upload-area]').forEach(function (input) {
    input.addEventListener('change', function () {
      var file = input.files[0];
      if (!file) return;
      var sel = document.getElementById(input.getAttribute('data-upload-for'));
      var grid = input.closest('.rn-pictures');
      var note = grid ? grid.nextElementSibling : input.parentNode.nextElementSibling;
      var tok = document.querySelector('input[name=csrf_token]');
      var fd = new FormData();
      fd.append('area', input.getAttribute('data-upload-area'));
      fd.append('files', file);
      if (note) note.textContent = 'Uploading…';
      fetch('/media/upload', { method: 'POST', body: fd, credentials: 'same-origin',
        headers: { 'Accept': 'application/json', 'X-CSRF-Token': tok ? tok.value : '' } })
        .then(function (r) { return r.json().then(function (d) { return { ok: r.ok, d: d }; }); })
        .then(function (res) {
          if (!res.ok || !res.d.path) throw new Error(res.d.error || 'The upload failed.');
          if (grid) {
            // A new tile, picked, before the Upload tile.
            var tile = document.createElement('label');
            tile.className = 'rn-picture'; tile.title = res.d.name;
            var r = document.createElement('input');
            r.type = 'radio'; r.name = input.getAttribute('data-upload-name'); r.value = res.d.path;
            var th = document.createElement('span'); th.className = 'rn-picture-thumb';
            var img = document.createElement('img'); img.src = '/media/' + input.getAttribute('data-upload-area') + '/' + encodeURIComponent(res.d.name); img.alt = '';
            th.appendChild(img);
            var lb = document.createElement('span'); lb.className = 'rn-picture-label'; lb.textContent = res.d.name;
            tile.appendChild(r); tile.appendChild(th); tile.appendChild(lb);
            grid.insertBefore(tile, input.parentNode);
            r.checked = true;
            r.dispatchEvent(new Event('change', { bubbles: true }));
          } else {
            var o = document.createElement('option');
            o.value = res.d.path; o.textContent = res.d.name;
            sel.appendChild(o); sel.value = res.d.path;
            sel.dispatchEvent(new Event('change', { bubbles: true }));
          }
          if (note) note.textContent = 'Uploaded. Save to use it.';
        })
        .catch(function (err) { if (note) note.textContent = err.message; })
        .finally(function () { input.value = ''; });
    });
  });
})();

// Identify: the button stays highlighted while the screen shows the name.
document.querySelectorAll('[data-identifying]').forEach(function (b) {
  setTimeout(function () { b.classList.remove('rn-on'); }, 1000 * parseInt(b.getAttribute('data-identifying'), 10));
  if (location.search.indexOf('msg=identify') >= 0) history.replaceState(null, '', location.pathname);
});

// Remove an uploaded picture from a picture choice (logo, background).
(function () {
  document.querySelectorAll('.rn-pictures .rn-picture').forEach(addRemove);
  new MutationObserver(function (ms) {
    ms.forEach(function (m) { m.addedNodes.forEach(function (n) { if (n.classList && n.classList.contains('rn-picture')) addRemove(n); }); });
  }).observe(document.body, { childList: true, subtree: true });
  function addRemove(tile) {
    var img = tile.querySelector('img');
    var m = img && /^\/media\/([a-z]+)\/([^\/]+)$/.exec(img.getAttribute('src'));
    if (!m || tile.querySelector('.rn-picture-remove')) return;
    var area = m[1], name = decodeURIComponent(m[2]);
    var b = document.createElement('button');
    b.type = 'button'; b.className = 'rn-picture-remove'; b.textContent = '×';
    b.title = 'Delete ' + name; b.setAttribute('aria-label', 'Delete ' + name);
    b.addEventListener('click', function (e) {
      e.preventDefault(); e.stopPropagation();
      if (!confirm('Delete ' + name + ' from this device?')) return;
      var tok = document.querySelector('input[name=csrf_token]');
      var body = new URLSearchParams({ csrf_token: tok ? tok.value : '', area: area, name: name });
      fetch('/media/delete', { method: 'POST', body: body, credentials: 'same-origin' }).then(function (r) {
        if (!r.ok || r.url.indexOf('error=') >= 0) throw new Error();
        var radio = tile.querySelector('input[type=radio]');
        var grid = tile.closest('.rn-pictures');
        // Deleting the picked one picks the first choice (None, or Charcoal).
        if (radio && radio.checked) {
          var first = grid.querySelector('input[type=radio]');
          if (first) { first.checked = true; first.dispatchEvent(new Event('change', { bubbles: true })); }
        }
        // The same picture is offered in the other picture choices too.
        document.querySelectorAll('.rn-pictures img').forEach(function (other) {
          if (other.getAttribute('src') === img.getAttribute('src')) {
            var t = other.closest('.rn-picture'), r2 = t.querySelector('input[type=radio]');
            if (r2 && r2.checked) { var f = t.closest('.rn-pictures').querySelector('input[type=radio]'); f.checked = true; f.dispatchEvent(new Event('change', { bubbles: true })); }
            t.remove();
          }
        });
      }).catch(function () { alert("Couldn't delete " + name + '.'); });
    });
    tile.appendChild(b);
  }
})();

// Sideways-scrolling rows (tabs, status bar): show the current tab and fade
// the edge that has more past it.
(function () {
  var rows = document.querySelectorAll('.rn-tabs, .rn-subtabs, .rn-statusbar');
  function mark(el) {
    var more = el.scrollWidth - el.clientWidth;
    el.classList.toggle('rn-more-left', more > 1 && el.scrollLeft > 1);
    el.classList.toggle('rn-more-right', more > 1 && el.scrollLeft < more - 1);
  }
  rows.forEach(function (el) {
    var cur = el.querySelector('a.active');
    if (cur && el.scrollWidth > el.clientWidth) {
      var r = cur.getBoundingClientRect(), box = el.getBoundingClientRect();
      if (r.left < box.left || r.right > box.right) el.scrollLeft += r.left - box.left - (box.width - r.width) / 2;
    }
    mark(el);
    el.addEventListener('scroll', function () { mark(el); }, { passive: true });
  });
  window.addEventListener('resize', function () { rows.forEach(mark); });
})();

// Slides page: the preview steps through the list (‹ ›, arrow keys, a
// thumbnail); each slide's switch turns it on or off without a reload.
(function () {
  var box = document.querySelector('[data-carousel]'), list = document.querySelector('[data-slide-list]');
  if (!box || !list) return;
  var stage = box.querySelector('.rn-carousel-stage'), img = box.querySelector('[data-carousel-img]');
  var count = box.querySelector('[data-carousel-count]'), label = box.querySelector('[data-carousel-name]');
  var i = 0;
  // Placeholders have no picture: the preview steps over them.
  function rows() { return Array.prototype.slice.call(list.children).filter(function (x) { return x.hasAttribute('data-src'); }); }
  function show(n) {
    var r = rows();
    if (!r.length) { box.hidden = true; return; }
    i = (n + r.length) % r.length;
    var li = r[i];
    img.src = li.getAttribute('data-src');
    count.textContent = (i + 1) + ' of ' + r.length;
    label.textContent = label.title = li.getAttribute('data-name');
    stage.classList.toggle('rn-off', li.classList.contains('rn-off'));
    r.forEach(function (x) { x.classList.toggle('rn-current', x === li); });
  }
  box.querySelector('[data-carousel-prev]').addEventListener('click', function () { show(i - 1); });
  box.querySelector('[data-carousel-next]').addEventListener('click', function () { show(i + 1); });
  box.tabIndex = 0;
  box.addEventListener('keydown', function (e) {
    if (e.key === 'ArrowLeft') { show(i - 1); e.preventDefault(); }
    if (e.key === 'ArrowRight') { show(i + 1); e.preventDefault(); }
  });
  list.addEventListener('click', function (e) {
    var t = e.target.closest('.rn-slide-thumb');
    if (!t) return;
    show(rows().indexOf(t.closest('li')));
    box.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
  });
  list.addEventListener('change', function (e) {
    var sw = e.target.closest('[data-slide-on]');
    if (!sw) return;
    var form = sw.form, li = form.closest('li'), on = sw.checked;
    var body = new URLSearchParams(new FormData(form));
    fetch(form.action, { method: 'POST', body: body, credentials: 'same-origin', headers: { Accept: 'application/json' } })
      .then(function (r) { if (!r.ok) throw new Error(); })
      .then(function () {
        li.classList.toggle('rn-off', !on);
        if (stage && rows()[i] === li) stage.classList.toggle('rn-off', !on);
      })
      .catch(function () { sw.checked = !on; alert("Couldn't change " + li.getAttribute('data-name') + '.'); });
  });
  show(0);
})();

// Tailscale's connection card: while connecting, waiting for the login or
// for approval, watch the add-on's state and reload when it moves on.
(function () {
  var card = document.querySelector('[data-ts-state]');
  if (!card) return;
  var shown = card.getAttribute('data-ts-state');
  if (shown === 'off' || shown === 'connected') return;
  function state(s) {
    if (!s.value || !s.value.enabled) return 'off';
    var x = (s.status && s.status.extra) || {};
    if (x.backend_state === 'Running') return 'connected';
    if (x.backend_state === 'NeedsMachineAuth') return 'approval';
    if (x.login_url && x.login_url.indexOf('https://') === 0) return 'login';
    return 'starting';
  }
  var timer = setInterval(function () {
    fetch('/api/sections/tailscale', { credentials: 'same-origin' }).then(function (r) { return r.ok ? r.json() : null; }).then(function (s) {
      if (s && state(s) !== shown) { clearInterval(timer); location.reload(); }
    }).catch(function () {});
  }, 3000);
})();

// Schedule lines show the days or the dates, whichever they repeat by.
(function () {
  document.documentElement.classList.add('js');
  document.querySelectorAll('[data-sched-row]').forEach(function (row) {
    var kind = row.querySelector('[data-sched-kind]');
    function show() { row.setAttribute('data-kind', kind.value); }
    kind.addEventListener('change', show);
    show();
  });
})();

// Selects marked data-autosubmit save as soon as they change, without a
// reload (a slide's scaling).
document.addEventListener('change', function (e) {
  var sel = e.target.closest && e.target.closest('select[data-autosubmit]');
  if (!sel) return;
  var form = sel.form, was = sel.getAttribute('data-was');
  if (was === null) {
    was = '';
    for (var i = 0; i < sel.options.length; i++) if (sel.options[i].defaultSelected) was = sel.options[i].value;
  }
  fetch(form.action, { method: 'POST', body: new URLSearchParams(new FormData(form)), credentials: 'same-origin', headers: { Accept: 'application/json' } })
    .then(function (r) { if (!r.ok) throw new Error(); sel.setAttribute('data-was', sel.value); })
    .catch(function () { sel.value = was; alert("Couldn't save that."); });
});

// Import a presentation file (.zip): sent as the request body, with
// progress, then on to the new presentation.
(function () {
  var form = document.querySelector('form[data-bundle-import]');
  if (!form) return;
  var status = form.querySelector('[data-upload-status]');
  form.addEventListener('submit', function (e) {
    e.preventDefault();
    var file = form.querySelector('input[type=file]').files[0];
    if (!file) return;
    var btn = form.querySelector('button');
    btn.disabled = true;
    var xhr = new XMLHttpRequest();
    xhr.open('PUT', '/display/presentations/import');
    xhr.setRequestHeader('X-CSRF-Token', form.getAttribute('data-csrf'));
    xhr.setRequestHeader('Content-Type', 'application/zip');
    xhr.upload.onprogress = function (ev) {
      if (ev.lengthComputable) status.textContent = 'Uploading… ' + Math.round(ev.loaded * 100 / ev.total) + '%';
    };
    xhr.upload.onload = function () { status.textContent = 'Importing…'; };
    xhr.onload = function () {
      if (xhr.status === 200) {
        try { location.href = JSON.parse(xhr.responseText).next; } catch (err) { location.reload(); }
      } else {
        btn.disabled = false;
        status.textContent = xhr.responseText || "Couldn't import that file.";
      }
    };
    xhr.onerror = function () { btn.disabled = false; status.textContent = "Couldn't import that file. Try again."; };
    xhr.send(file);
  });
})();

// Switches marked data-submit-on-change send their form at once.
document.addEventListener('change', function (e) {
  var el = e.target.closest && e.target.closest('input[data-submit-on-change]');
  if (el && el.form) el.form.submit();
});

// Sound level: poll while a meter is on screen and the page is visible.
(function () {
  var meters = document.querySelectorAll('[data-level]');
  if (!meters.length) return;
  var FLOOR = -60;
  function pct(db) { return Math.max(0, Math.min(100, Math.round((db - FLOOR) / -FLOOR * 100))); }
  function show(d) {
    meters.forEach(function (m) {
      ['left', 'right'].forEach(function (ch) {
        var bar = m.querySelector('[data-level-bar="' + ch + '"]');
        var db = d && d.live ? d[ch] : FLOOR;
        bar.className = 'rn-meter-' + pct(db) + (db > -1 ? ' hot' : '');
      });
      var text = m.querySelector('[data-level-text]');
      var t;
      if (!d) t = '—';
      else if (d.error) t = d.error;
      else if (!d.live || Math.max(d.left, d.right) <= FLOOR) t = 'Silent';
      else t = 'Peak ' + Math.round(Math.max(d.left, d.right)).toString().replace('-', '−') + ' dB';
      if (text.textContent !== t) text.textContent = t;
    });
  }
  var busy = false;
  setInterval(function () {
    if (busy || document.visibilityState !== 'visible') return;
    busy = true;
    fetch('/api/audio/level', { credentials: 'same-origin', cache: 'no-store' })
      .then(function (r) { return r.ok ? r.json() : null; })
      .then(show)
      .catch(function () { show(null); })
      .then(function () { busy = false; });
  }, 150);
})();
