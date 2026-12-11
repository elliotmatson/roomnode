// The phone remote (docs/design/remote.md). Every address is relative, so
// the same page works at the room's /remote/ and the orchestrator's /r/.
(function () {
  "use strict";
  var $ = function (id) { return document.getElementById(id); };
  var state = null, busy = false, pollTimer = null, previewTimer = null;
  // A link to several rooms: the room picked, kept for this tab.
  var room = "";
  try { room = sessionStorage.getItem("rn-room") || ""; } catch (e) {}
  function withRoom(path) { return room ? path + (path.indexOf("?") < 0 ? "?" : "&") + "room=" + encodeURIComponent(room) : path; }

  function show(id) {
    ["loading", "pair", "ended", "app"].forEach(function (m) { $(m).hidden = m !== id; });
  }

  function api(method, path, body) {
    var opts = { method: method, credentials: "same-origin", headers: {} };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    return fetch(path, opts).then(function (r) {
      return r.json().catch(function () { return {}; }).then(function (j) { return { status: r.status, body: j }; });
    });
  }

  function say(text, kind) {
    var m = $("msg");
    m.textContent = text || "";
    m.className = kind || "";
  }

  // ---- state ----

  function load() {
    return api("GET", withRoom("api/state")).then(function (r) {
      if (r.status === 200) {
        state = r.body;
        show("app");
        render();
        return;
      }
      stopTimers();
      if (r.status === 401 && r.body.pair) {
        show("pair");
        fromHash();
        return;
      }
      $("ended-title").textContent = r.status === 401 ? "This link has ended" : "Not available";
      $("ended-text").textContent = r.body.error || "Ask whoever sent it for a new one.";
      show("ended");
    }, function () {
      if (state) say("Can't reach the room. Trying again…", "bad");
      else { $("ended-title").textContent = "Can't connect"; $("ended-text").textContent = "Check the phone's network and try again."; show("ended"); }
    });
  }

  function thumb(box, slide) {
    box.textContent = "";
    box.hidden = !(slide && slide.thumb); // the orchestrator has no pictures of a room's slides
    if (slide && slide.thumb) {
      var img = document.createElement("img");
      img.alt = "";
      img.src = slide.thumb;
      box.appendChild(img);
    }
  }

  function render() {
    var s = state;
    $("room").textContent = s.room || "Remote";
    document.title = (s.room || "Remote") + " remote";
    $("until").textContent = s.until || "";
    var rooms = s.rooms || [], pick = $("room-pick");
    $("rooms").hidden = rooms.length < 2;
    var rsig = JSON.stringify(rooms.map(function (x) { return [x.id, x.name, x.playing, x.live]; }));
    if (pick.getAttribute("data-sig") !== rsig) {
      pick.textContent = "";
      rooms.forEach(function (x) {
        var o = document.createElement("option");
        o.value = x.id;
        o.textContent = x.name + (x.live ? (x.playing ? " · " + x.playing : "") : " · offline");
        pick.appendChild(o);
      });
      pick.setAttribute("data-sig", rsig);
    }
    if (s.room_id) { pick.value = s.room_id; room = s.room_id; }
    $("offline").hidden = s.live;
    $("old").hidden = s.can;

    var onPres = s.playing && (s.source === "Presentation" || s.source === "Idle" || !s.source);
    var now = onPres ? "Playing " + s.playing + (s.paused ? ", paused" : "") : (s.source ? "Showing " + s.source : "Nothing on screen");
    $("now").textContent = now;
    $("override").hidden = !s.override;
    $("override").textContent = s.override ? "Instead of the schedule: " + s.override : "";

    $("pres").hidden = !(s.can && onPres);
    if (onPres) {
      thumb($("cur-thumb"), s.slide);
      thumb($("next-thumb"), s.next);
      $("cur-label").textContent = s.slide ? s.slide.label : "";
      $("next-label").textContent = s.next ? s.next.label : "None";
      var p = $("pause");
      p.textContent = s.paused ? "Resume" : "Pause";
      p.setAttribute("data-do", s.paused ? "resume" : "pause");
    }

    $("play").hidden = !s.can;
    var sel = $("play-id"), keep = sel.value, opts = (s.presentations || []).concat([{ id: "", name: "Nothing" }]);
    var sig = JSON.stringify(opts);
    if (sel.getAttribute("data-sig") !== sig) {
      sel.textContent = "";
      opts.forEach(function (o) {
        var e = document.createElement("option");
        e.value = o.id;
        e.textContent = o.name;
        sel.appendChild(e);
      });
      sel.setAttribute("data-sig", sig);
      if (keep && opts.some(function (o) { return o.id === keep; })) sel.value = keep;
    }

    var list = $("source-list");
    list.textContent = "";
    (s.sources || []).forEach(function (src) {
      var b = document.createElement("button");
      b.type = "button";
      if (src.name === s.source) b.className = "on";
      var n = document.createElement("span");
      n.textContent = src.name;
      var k = document.createElement("small");
      k.textContent = src.name === s.source ? src.label + " · on screen" : src.label;
      b.appendChild(n);
      b.appendChild(k);
      b.addEventListener("click", function () { act({ action: "source", source: src.name }); });
      list.appendChild(b);
    });
    $("sources").hidden = !s.can || !(s.sources || []).length;
    $("back").hidden = !(s.can && s.back);

    $("preview").hidden = !s.preview;
    $("nopreview").hidden = !!s.preview;
    if (s.preview && !previewTimer) refreshPreview();
  }

  function refreshPreview() {
    var img = $("preview");
    var next = new Image();
    next.onload = function () { img.src = next.src; };
    next.src = withRoom("api/preview?t=" + Date.now());
    previewTimer = setTimeout(function () { previewTimer = null; if (!document.hidden && state && state.preview) refreshPreview(); }, 4000);
  }

  function stopTimers() {
    clearInterval(pollTimer); pollTimer = null;
    clearTimeout(previewTimer); previewTimer = null;
  }

  function startPolling() {
    clearInterval(pollTimer);
    pollTimer = setInterval(function () { if (!document.hidden && !busy) load(); }, 3000);
  }

  // ---- actions ----

  function act(req) {
    if (busy) return;
    busy = true;
    document.querySelectorAll("#app button").forEach(function (b) { b.disabled = true; });
    say("Sending…");
    if (room) req.room = room;
    api("POST", "api/do", req).then(function (r) {
      if (r.status === 200 && r.body.ok) say("Done.", "ok");
      else if (r.status === 200 && r.body.pending) say(r.body.message || "Sent. The room does it when it's back.");
      else say(r.body.message || r.body.error || "That didn't work.", "bad");
      if (r.status === 401) { load(); }
    }, function () { say("Can't reach the room.", "bad"); }).then(function () {
      busy = false;
      document.querySelectorAll("#app button").forEach(function (b) { b.disabled = false; });
      setTimeout(function () { if ($("msg").className !== "bad") say(""); }, 2500);
      load();
    });
  }

  document.addEventListener("click", function (e) {
    var b = e.target.closest ? e.target.closest("[data-do]") : null;
    if (b) act({ action: b.getAttribute("data-do") });
  });
  $("room-pick").addEventListener("change", function () {
    room = this.value;
    try { sessionStorage.setItem("rn-room", room); } catch (e) {}
    $("play-id").removeAttribute("data-sig");
    clearTimeout(previewTimer); previewTimer = null;
    load();
  });
  $("play-go").addEventListener("click", function () {
    act({ action: "play", id: $("play-id").value, for: $("play-for").value });
  });

  // ---- pairing (on the room) ----

  function pair(code) {
    $("pair-msg").textContent = "";
    api("POST", "api/pair", { code: code }).then(function (r) {
      if (r.status === 200) { $("pair-code").value = ""; show("loading"); load().then(function () { if (state) startPolling(); }); return; }
      $("pair-msg").textContent = r.body.error || "That code didn't work.";
    }, function () { $("pair-msg").textContent = "Can't reach the room."; });
  }

  // A QR code on the TV opens /remote/#123456: use the code, then drop it
  // from the address.
  function fromHash() {
    var code = (location.hash || "").replace(/^#/, "");
    if (/^[0-9]{6}$/.test(code)) {
      history.replaceState(null, "", location.pathname);
      pair(code);
    }
  }

  $("pair-form").addEventListener("submit", function (e) {
    e.preventDefault();
    var code = $("pair-code").value.replace(/\D/g, "");
    if (code.length === 6) pair(code);
    else $("pair-msg").textContent = "Enter the 6 digits shown on the TV.";
  });

  document.addEventListener("visibilitychange", function () {
    if (!document.hidden && state) { load(); if (state.preview && !previewTimer) refreshPreview(); }
  });

  load().then(function () { if (state) startPolling(); });
})();
