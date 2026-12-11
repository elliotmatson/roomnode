// Orchestrator UI behaviour. Every page works without this script; it adds:
//  - confirmation prompts for forms with data-confirm (data-confirm-rollout
//    builds the question from the form's choices)
//  - one-click actions (forms with data-async) that report in a toast
//  - live refresh of [data-live-id] regions when <body data-live="N">, with
//    a banner when the orchestrator can't be reached
//  - a screen preview that reloads while the page is open ([data-preview])
//  - Copy buttons ([data-copy]), Show/Hide for passwords ([data-showpw]),
//    the narrow-screen Menu, the fleet-settings "Set for ..." boxes, and
//    the presentation schedule's days or dates
(function () {
  "use strict";
  document.documentElement.classList.add("js");

  // "Start updating 12 rooms to 0.9.0? ...", from the form's choices.
  function rolloutQuestion(f) {
    var rel = f.querySelector("[name=release_id]"), grp = f.querySelector("[name=group]");
    var ver = rel && rel.selectedOptions[0] ? rel.selectedOptions[0].textContent : "this update";
    var opt = grp && grp.selectedOptions[0];
    var n = opt ? parseInt(opt.getAttribute("data-rooms") || "0", 10) : 0;
    var rooms = n === 1 ? "1 room" : n + " rooms";
    if (opt && opt.value) rooms += " in " + opt.value;
    var plan = f.querySelector("[name=plan]:checked");
    var how = plan && plan.value === "all" ? " all at once" : ", a few first";
    return "Start updating " + rooms + " to " + ver + how + "? Screens restart during the update.";
  }

  // A form with data-warn-off="<checkbox name>" asks first when that box
  // was ticked and now isn't (and, with data-warn-on, that box is ticked:
  // the fleet-settings "Set for ..." box).
  function turnsOff(f) {
    var name = f.getAttribute("data-warn-off");
    if (!name) return false;
    var box = f.querySelector('input[type=checkbox][name="' + name + '"]');
    if (!box || box.checked || !box.defaultChecked && !f.hasAttribute("data-warn-on")) return false;
    var on = f.getAttribute("data-warn-on");
    if (on) {
      var set = f.querySelector('input[type=checkbox][name="' + on + '"]');
      if (!set || !set.checked) return false;
    }
    return true;
  }

  var toastTimer;
  function toast(msg, kind) {
    var t = document.getElementById("rn-toast");
    if (!t) return;
    t.textContent = msg;
    t.className = "rn-msg rn-toast " + (kind || "info");
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.hidden = true; }, 7000);
  }

  // A reply that isn't the JSON the page expects, in plain words.
  function replyProblem(status) {
    if (status === 401 || status === 403) return "You've been signed out, or the page is out of date. Reload the page and try again.";
    if (status === 413) return "That's too big to send.";
    return "The orchestrator had a problem. Try again.";
  }

  document.addEventListener("submit", function (ev) {
    var f = ev.target;
    if (!(f instanceof HTMLFormElement)) return;
    var q = f.getAttribute("data-confirm");
    if (f.hasAttribute("data-confirm-rollout")) q = rolloutQuestion(f);
    if (!q && turnsOff(f)) q = f.getAttribute("data-warn-text");
    if (q && !window.confirm(q)) {
      ev.preventDefault();
      return;
    }
    if (!f.hasAttribute("data-async")) return;
    ev.preventDefault();
    var btn = f.querySelector("button[type=submit],button:not([type])");
    if (btn) { btn.disabled = true; btn.classList.add("rn-busy"); }
    toast("Sending…", "info");
    var csrf = f.querySelector("[name=csrf]");
    fetch(f.action, {
      method: "POST",
      credentials: "same-origin",
      headers: {
        "Accept": "application/json",
        "Content-Type": "application/x-www-form-urlencoded",
        "X-CSRF-Token": csrf ? csrf.value : ""
      },
      body: new URLSearchParams(new FormData(f)).toString()
    }).then(function (r) {
      return r.json().catch(function () { return { ok: false, error: replyProblem(r.status) }; });
    }).then(function (j) {
      toast(j.message || j.error || (j.ok ? "Done." : "That didn't work."), j.ok ? "ok" : (j.pending ? "warn" : "bad"));
      refresh();
    }).catch(function () {
      toast("Can't reach the orchestrator. Check your connection and try again.", "bad");
    }).finally(function () {
      if (btn) { btn.disabled = false; btn.classList.remove("rn-busy"); }
    });
  });

  // Live regions: re-fetch this page and swap in the marked parts. After
  // two failed tries a banner says the data is stale and the dots go grey.
  var busy = false, fails = 0;
  function stale(on, text) {
    var b = document.getElementById("rn-stale");
    if (b) {
      if (text) b.textContent = text;
      b.hidden = !on;
    }
    document.body.classList.toggle("rn-stale", on);
  }
  function refresh() {
    if (busy || document.hidden) return;
    busy = true;
    fetch(location.href, { credentials: "same-origin", headers: { "Accept": "text/html" } })
      .then(function (r) {
        if (r.url.indexOf("/ui/login") >= 0) throw new Error("signed-out");
        if (!r.ok) throw new Error("status");
        return r.text();
      })
      .then(function (html) {
        fails = 0;
        stale(false);
        var doc = new DOMParser().parseFromString(html, "text/html");
        document.querySelectorAll("[data-live-id]").forEach(function (el) {
          var id = el.getAttribute("data-live-id");
          var next = doc.querySelector('[data-live-id="' + id + '"]');
          if (next && next.innerHTML !== el.innerHTML) el.replaceWith(document.importNode(next, true));
        });
        var side = document.querySelector(".rn-nav"), nside = doc.querySelector(".rn-nav");
        if (side && nside && side.innerHTML !== nside.innerHTML) side.replaceWith(document.importNode(nside, true));
      })
      .catch(function (e) {
        if (e && e.message === "signed-out") {
          stale(true, "You've been signed out. Reload the page to sign in again.");
          clearInterval(timer);
          return;
        }
        if (++fails >= 2) stale(true, "Can't reach the orchestrator. Trying again…");
      })
      .finally(function () { busy = false; });
  }
  var live = parseInt(document.body.getAttribute("data-live") || "0", 10);
  var timer = live > 0 ? setInterval(refresh, live * 1000) : 0;

  // Fleet-settings pages: a setting's control is disabled until its
  // "Set for ..." box is ticked (unticked values aren't saved anyway).
  document.querySelectorAll("[data-sethere]").forEach(function (row) {
    var box = row.querySelector(".rn-sethere input");
    var val = row.querySelector(".rn-layer-value");
    if (!box || !val) return;
    function sync() { val.disabled = !box.checked; }
    box.addEventListener("change", function () {
      sync();
      if (box.checked) {
        var first = val.querySelector("input:not([type=hidden]),select,textarea");
        if (first) first.focus();
      }
    });
    sync();
  });

  // Copy buttons.
  document.querySelectorAll("[data-copy]").forEach(function (b) {
    var src = document.getElementById(b.getAttribute("data-copy"));
    if (!src || !navigator.clipboard) return;
    b.hidden = false;
    b.addEventListener("click", function () {
      navigator.clipboard.writeText(src.textContent.trim()).then(function () {
        b.textContent = "Copied";
        setTimeout(function () { b.textContent = "Copy"; }, 2000);
      }, function () { toast("Couldn't copy. Select the text and copy it yourself.", "warn"); });
    });
  });

  // Share buttons (phones): the native share sheet for a link.
  document.querySelectorAll("[data-share]").forEach(function (b) {
    var src = document.getElementById(b.getAttribute("data-share"));
    if (!src || !navigator.share) return;
    b.hidden = false;
    b.addEventListener("click", function () {
      navigator.share({ url: src.textContent.trim() }).catch(function () {});
    });
  });

  // Show / Hide a password.
  document.querySelectorAll("[data-showpw]").forEach(function (b) {
    var input = document.getElementById(b.getAttribute("data-showpw"));
    if (!input) return;
    b.hidden = false;
    b.addEventListener("click", function () {
      var show = input.type === "password";
      input.type = show ? "text" : "password";
      b.textContent = show ? "Hide" : "Show";
      b.setAttribute("aria-pressed", show ? "true" : "false");
      input.focus();
    });
  });

  // Narrow screens: the sidebar folds into a Menu button.
  var menu = document.querySelector(".rn-menu-btn");
  if (menu) menu.addEventListener("click", function () {
    var side = menu.closest(".rn-side");
    var open = side.classList.toggle("open");
    menu.setAttribute("aria-expanded", open ? "true" : "false");
  });

  // Screen preview: reload the image every few seconds while visible.
  document.querySelectorAll("[data-preview]").forEach(function (box) {
    var url = box.getAttribute("data-preview");
    var img = box.querySelector("img");
    var empty = box.querySelector(".rn-preview-empty");
    function load() {
      if (document.hidden) return;
      var probe = new Image();
      probe.onload = function () {
        img.src = probe.src;
        img.hidden = false;
        if (empty) empty.hidden = true;
      };
      probe.src = url + "?t=" + Date.now();
    }
    var every = parseInt(box.getAttribute("data-preview-every") || "4", 10);
    setInterval(load, every * 1000);
  });
  // Schedule lines show the days or the dates, whichever they repeat by.
  document.querySelectorAll("[data-sched-row]").forEach(function (row) {
    var kind = row.querySelector("[data-sched-kind]");
    function show() { row.setAttribute("data-kind", kind.value); }
    kind.addEventListener("change", show);
    show();
  });
})();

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
    xhr.open('PUT', '/ui/presentations/import');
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
