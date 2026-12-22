/* Eridian downloads page: platform tabs, OS detection, processor switch (it
   marks the file to download and rewrites the commands), copy buttons and
   the size/SHA-256 cells. Runs offline; makes no requests. */
(function () {
  "use strict";
  var root = document.documentElement;
  var tabs = [].slice.call(document.querySelectorAll('[role="tab"]'));
  var panels = tabs.map(function (t) { return document.getElementById(t.getAttribute("aria-controls")); });

  var archSet = document.querySelector("fieldset.arch");
  function select(i, focus) {
    tabs.forEach(function (t, j) {
      var on = j === i;
      t.setAttribute("aria-selected", on ? "true" : "false");
      t.tabIndex = on ? 0 : -1;
      panels[j].hidden = !on;
    });
    /* Windows has one file (x64), so the processor choice does not apply. */
    if (archSet) archSet.disabled = tabs[i].getAttribute("data-os") === "windows";
    if (focus) tabs[i].focus();
  }
  function indexOf(os) {
    for (var i = 0; i < tabs.length; i++) if (tabs[i].getAttribute("data-os") === os) return i;
    return -1;
  }
  tabs.forEach(function (t, i) {
    t.addEventListener("click", function () { select(i, false); });
    t.addEventListener("keydown", function (e) {
      var n = tabs.length, to = -1;
      if (e.key === "ArrowRight" || e.key === "ArrowDown") to = (i + 1) % n;
      else if (e.key === "ArrowLeft" || e.key === "ArrowUp") to = (i + n - 1) % n;
      else if (e.key === "Home") to = 0;
      else if (e.key === "End") to = n - 1;
      if (to < 0) return;
      e.preventDefault();
      select(to, true);
    });
  });

  /* Platform from the user agent string only. */
  function detect(ua) {
    var arch = /aarch64|arm64|armv8/i.test(ua) ? "arm64" : "amd64";
    if (/Windows/i.test(ua)) return { os: "windows", arch: "amd64", name: "Windows" };
    if (/Android/i.test(ua)) return null;
    if (/Ubuntu|Debian|Mint/i.test(ua)) return { os: "deb", arch: arch, name: "Debian / Ubuntu" };
    if (/Fedora|Red Hat|RHEL|CentOS|Rocky|Alma/i.test(ua)) return { os: "rpm", arch: arch, name: "an RPM-based Linux" };
    if (/Linux|X11/i.test(ua)) return { os: "deb", arch: arch, name: "Linux", generic: true };
    return null;
  }

  /* Processor switch: file names inside commands carry both spellings, and
     the table row of the chosen processor becomes the download button. */
  var names = [].slice.call(document.querySelectorAll("[data-arm64]"));
  names.forEach(function (el) { el.setAttribute("data-amd64", el.textContent); });
  var archRe = { amd64: /amd64|x86_64/, arm64: /arm64|aarch64/ };
  function setArch(a) {
    names.forEach(function (el) { el.textContent = el.getAttribute("data-" + a); });
    panels.forEach(function (p) {
      var rows = [].slice.call(p.querySelectorAll("tr[data-file]"));
      rows.forEach(function (row) {
        var on = rows.length === 1 || archRe[a].test(row.getAttribute("data-file"));
        var cell = row.children[1], tag = row.querySelector(".tag");
        row.classList.toggle("chosen", on);
        if (tag) tag.parentNode.removeChild(tag);
        if (on && rows.length > 1 && cell) {
          tag = document.createElement("span");
          tag.className = "tag"; tag.textContent = "Selected";
          cell.appendChild(tag);
        }
      });
    });
  }
  setArch("amd64");
  var radios = [].slice.call(document.querySelectorAll('input[name="arch"]'));
  radios.forEach(function (r) {
    r.addEventListener("change", function () { if (r.checked) setArch(r.value); });
  });

  var found = detect(navigator.userAgent || "");
  var note = document.getElementById("detect");
  var start = 0;
  if (found) {
    start = Math.max(indexOf(found.os), 0);
    tabs[start].classList.add("detected");
    if (found.arch === "arm64") {
      radios.forEach(function (r) { r.checked = r.value === "arm64"; });
      setArch("arm64");
    }
    if (note) {
      note.textContent = found.generic
        ? "This browser runs on Linux. Pick your distribution below."
        : "This browser runs on " + found.name + ". That tab is selected below.";
      note.hidden = false;
    }
  } else if (note) {
    note.textContent = "Eridian runs on Linux and Windows servers. Pick the server's platform below.";
    note.hidden = false;
  }
  /* A link such as /download/#windows opens that tab. */
  var hash = indexOf((location.hash || "").slice(1));
  select(hash >= 0 ? hash : start, false);
  window.addEventListener("hashchange", function () {
    var i = indexOf((location.hash || "").slice(1));
    if (i >= 0) select(i, false);
  });

  /* Copy buttons. */
  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) return navigator.clipboard.writeText(text);
    return new Promise(function (ok, fail) {
      var ta = document.createElement("textarea");
      ta.value = text; ta.setAttribute("readonly", ""); ta.style.position = "fixed"; ta.style.opacity = "0";
      document.body.appendChild(ta); ta.select();
      var done = false;
      try { done = document.execCommand("copy"); } catch (e) { done = false; }
      document.body.removeChild(ta);
      if (done) ok(); else fail(new Error("copy failed"));
    });
  }
  var said = document.createElement("p");
  said.className = "sr-only"; said.setAttribute("role", "status");
  document.body.appendChild(said);
  /* A Copy button for the text of el (read when pressed, so it follows the
     processor switch). what names the thing for screen readers. */
  function copyButton(el, what, mini) {
    var b = document.createElement("button");
    b.type = "button"; b.className = mini ? "copy mini" : "copy"; b.textContent = "Copy";
    if (what) b.setAttribute("aria-label", "Copy " + what);
    b.addEventListener("click", function () {
      copyText(el.textContent.replace(/\n$/, "")).then(function () {
        b.textContent = "Copied"; b.classList.add("done");
        said.textContent = "Copied" + (what ? " " + what : "");
      }, function () {
        b.textContent = "Select and copy";
        var r = document.createRange(); r.selectNodeContents(el);
        var sel = window.getSelection(); sel.removeAllRanges(); sel.addRange(r);
      }).then(function () {
        setTimeout(function () { b.textContent = "Copy"; b.classList.remove("done"); said.textContent = ""; }, 1800);
      });
    });
    return b;
  }

  /* Sizes, digests and the signing key from the data block in the page. */
  var data = {};
  try { data = JSON.parse(document.getElementById("release-data").textContent); } catch (e) { data = {}; }
  function known(v) { return v !== undefined && v !== null && v !== "" && v !== "TBD"; }
  function size(n) {
    if (n >= 1048576) return (n / 1048576).toFixed(1) + " MiB";
    if (n >= 1024) return (n / 1024).toFixed(1) + " KiB";
    return n + " bytes";
  }
  (data.files || []).forEach(function (f) {
    var row = document.querySelector('tr[data-file="' + f.file + '"]');
    if (!row) return;
    var s = row.querySelector("[data-size]"), h = row.querySelector("[data-sha]");
    if (s && known(f.size_bytes)) s.textContent = size(Number(f.size_bytes));
    if (h && known(f.sha256)) {
      h.textContent = "";
      var c = document.createElement("code"); c.textContent = f.sha256; h.appendChild(c);
      h.appendChild(copyButton(c, "the SHA-256 of " + f.file, true));
    }
  });
  [["key", data.public_key], ["fingerprint", data.key_fingerprint]].forEach(function (p) {
    if (!known(p[1])) return;
    [].forEach.call(document.querySelectorAll('[data-key="' + p[0] + '"]'), function (el) { el.textContent = p[1]; });
  });
  [].forEach.call(document.querySelectorAll("[data-key]"), function (el) {
    el.parentNode.appendChild(copyButton(el, el.getAttribute("data-key") === "key" ? "the public key" : "the key fingerprint", true));
  });

  [].forEach.call(document.querySelectorAll(".cmd"), function (box) {
    box.appendChild(copyButton(box.querySelector("pre"), "", false));
  });

  root.classList.remove("no-js");
  root.classList.add("js");
})();
