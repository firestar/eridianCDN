// Eridian documentation pages (tutorial, usage reference, AI assistants).
//  - ?embed=1 hides the header, document switch, contents list and footer.
//  - The contents list marks the section being read; on a narrow screen it
//    is a bar that opens on request.
//  - Headings get a link to themselves, code blocks a copy button, table
//    cells their column name (shown when a table is stacked on a phone).
//  - The page's one drawing is built from the parts in assets/world.js.
// Nothing is requested or stored. Without this script the pages still read.
(function () {
  "use strict";
  var d = document, root = d.documentElement;
  if (/[?&]embed=1(?:&|$)/.test(location.search)) root.classList.add("embed");
  root.classList.add("js");

  function $(s, c) { return (c || d).querySelector(s); }
  function $$(s, c) { return Array.prototype.slice.call((c || d).querySelectorAll(s)); }
  function el(tag, cls, text) {
    var e = d.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  var live = el("p", "sr-only");
  live.setAttribute("role", "status");
  d.body.appendChild(live);

  // ---- Contents list ----
  var toc = $(".toc"), toggle = $(".toc-toggle"), now = $(".toc-now");
  var links = $$(".toc-list a");
  var heads = links.map(function (a) { return d.getElementById(a.getAttribute("href").slice(1)); });
  var current = -2;

  function setOpen(open) {
    toc.classList.toggle("open", open);
    toggle.setAttribute("aria-expanded", open ? "true" : "false");
  }
  function spy() {
    var line = (parseFloat(getComputedStyle(root).scrollPaddingTop) || 88) + 16, cur = -1;
    for (var i = 0; i < heads.length; i++) {
      if (heads[i] && heads[i].getBoundingClientRect().top <= line) cur = i;
    }
    if (cur >= 0 && window.innerHeight + window.pageYOffset >= root.scrollHeight - 2) cur = heads.length - 1;
    if (cur === current) return;
    current = cur;
    links.forEach(function (a, i) {
      if (i === cur) a.setAttribute("aria-current", "location"); else a.removeAttribute("aria-current");
    });
    if (now) now.textContent = cur < 0 ? "" : links[cur].textContent;
    if (cur >= 0 && toc.scrollHeight > toc.clientHeight) {
      var r = links[cur].getBoundingClientRect(), t = toc.getBoundingClientRect();
      if (r.top < t.top) toc.scrollTop -= t.top - r.top + 8;
      else if (r.bottom > t.bottom) toc.scrollTop += r.bottom - t.bottom + 8;
    }
  }
  if (toc && toggle && links.length) {
    toggle.removeAttribute("hidden");
    toggle.addEventListener("click", function () { setOpen(!toc.classList.contains("open")); });
    links.forEach(function (a) { a.addEventListener("click", function () { setOpen(false); }); });
    d.addEventListener("keydown", function (e) {
      if (e.key === "Escape" && toc.classList.contains("open")) { setOpen(false); toggle.focus(); }
    });
    d.addEventListener("click", function (e) {
      if (toc.classList.contains("open") && !toc.contains(e.target)) setOpen(false);
    });
    var waiting = false;
    var onScroll = function () {
      if (waiting) return;
      waiting = true;
      requestAnimationFrame(function () { waiting = false; spy(); });
    };
    window.addEventListener("scroll", onScroll, { passive: true });
    window.addEventListener("resize", onScroll);
    spy();
  }

  // ---- Links to headings ----
  $$("main h2[id], main h3[id]").forEach(function (h) {
    var a = el("a", "h-link", "#");
    a.href = "#" + h.id;
    a.setAttribute("aria-label", "Link to this section: " + h.textContent.trim());
    h.appendChild(a);
  });

  // ---- Code blocks: frame, label, copy button ----
  function legacyCopy(text) {
    var ta = el("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.cssText = "position:fixed;top:0;left:-999px";
    d.body.appendChild(ta);
    ta.select();
    var ok = false;
    try { ok = d.execCommand("copy"); } catch (e) { ok = false; }
    d.body.removeChild(ta);
    return ok;
  }
  function copy(text, done) {
    if (navigator.clipboard && window.isSecureContext) {
      navigator.clipboard.writeText(text).then(function () { done(true); }, function () { done(legacyCopy(text)); });
    } else {
      done(legacyCopy(text));
    }
  }
  $$("main pre").forEach(function (pre) {
    var tool = pre.getAttribute("data-tool"), sample = pre.getAttribute("data-sample");
    var tight = !!pre.closest("td");
    var box = el("div", tight ? "code tight" : "code");
    var btn = el("button", "copy", "Copy");
    btn.type = "button";
    var what = tool ? "arguments for " + tool : sample ? sample.split("/").pop() : "commands";
    btn.setAttribute("aria-label", "Copy " + what);
    var timer;
    btn.addEventListener("click", function () {
      copy(pre.textContent, function (ok) {
        btn.focus();
        if (!ok) {
          var sel = window.getSelection(), range = d.createRange();
          range.selectNodeContents(pre);
          sel.removeAllRanges();
          sel.addRange(range);
        }
        btn.textContent = ok ? "Copied" : "Selected";
        live.textContent = ok ? "Copied " + what + "." : "Could not copy. The text is selected: press Ctrl+C.";
        clearTimeout(timer);
        timer = setTimeout(function () { btn.textContent = "Copy"; live.textContent = ""; }, 2000);
      });
    });
    pre.parentNode.insertBefore(box, pre);
    if (tight) {
      box.appendChild(pre);
      box.appendChild(btn);
      return;
    }
    var head = el("div", "code-head"), label = el("span", "code-what");
    if (tool) {
      label.appendChild(el("b", "", tool));
      label.appendChild(el("span", "", pre.getAttribute("data-read-only") === "true" ? "read-only" : "can make changes"));
    } else {
      // data-what names a block that is not a command ("HTML", a file name).
      label.textContent = sample ? sample.split("/").pop() : (pre.getAttribute("data-what") || "Terminal");
    }
    head.appendChild(label);
    head.appendChild(btn);
    box.appendChild(head);
    box.appendChild(pre);
  });
  // A block that scrolls sideways can be scrolled from the keyboard.
  function scrollable() {
    $$("main pre").forEach(function (pre) {
      if (pre.scrollWidth > pre.clientWidth + 1) {
        pre.setAttribute("tabindex", "0");
        pre.setAttribute("role", "region");
        pre.setAttribute("aria-label", "Code, scrolls sideways");
      } else {
        pre.removeAttribute("tabindex");
        pre.removeAttribute("role");
        pre.removeAttribute("aria-label");
      }
    });
  }
  scrollable();
  window.addEventListener("resize", scrollable);

  // ---- Tables: column names on cells, roles kept when rows are stacked ----
  $$("main table").forEach(function (t) {
    var names = $$("thead th", t).map(function (th) { return th.textContent.trim(); });
    t.setAttribute("role", "table");
    $$("thead, tbody", t).forEach(function (g) { g.setAttribute("role", "rowgroup"); });
    $$("tr", t).forEach(function (r) { r.setAttribute("role", "row"); });
    $$("th", t).forEach(function (h) { h.setAttribute("role", "columnheader"); });
    $$("td", t).forEach(function (c) {
      c.setAttribute("role", "cell");
      c.setAttribute("data-th", names[c.cellIndex] || "");
    });
  });

  // ---- The page's drawing ----
  var W = window.EridianWorld, svg = $("svg[data-scene]");
  function at(x, y, inner, cls) {
    return '<g' + (cls ? ' class="' + cls + '"' : '') + ' transform="translate(' + x + ' ' + y + ')">' + inner + '</g>';
  }
  function path(cls, dd) { return '<path class="' + cls + '" d="' + dd + '"/>'; }
  function badge(x, y, t) {
    return '<g class="d-badge"><circle cx="' + x + '" cy="' + y + '" r="9.5"/><text x="' + x + '" y="' + (y + 4.4) + '">' + t + '</text></g>';
  }
  // The controller is drawn as a lighthouse on its own island: it guides the
  // servers and carries nothing itself.
  function controller(x, y) { return W.island(x, y, 30) + W.lighthouse(x - 2, y - 1); }

  var scenes = {
    // Tutorial: one controller, servers n1 and n2, and a visitor.
    tutorial: function (narrow) {
      if (narrow) {
        return { box: "0 0 360 372", svg:
          path("w-ctl", "M60 84Q34 150 76 214") + path("w-ctl", "M112 60Q178 30 236 72") +
          path("w-lane", "M136 214L232 118") +
          path("w-route-off", "M280 318Q200 312 140 252") + path("w-route", "M314 284Q336 200 296 116") +
          controller(84, 66) + W.server(104, 232, { lit: true, flag: true, copy: true, look: 0 }) +
          W.server(264, 96, { lit: true, flag: true, copy: true, look: 1 }) +
          at(186, 170, W.boat()) + at(308, 318, W.visitor(), "w-hello") +
          W.label(84, 112, "controller") + W.label(104, 282, "n1", "agent · lookup · edge") +
          W.label(264, 146, "n2", "agent · edge") + W.label(186, 196, "hello.txt", "", "w-quiet") +
          W.label(308, 346, "visitor") + badge(206, 300, "1") + badge(330, 210, "2") };
      }
      return { box: "0 0 680 290", svg:
        path("w-ctl", "M146 100Q226 112 296 172") + path("w-ctl", "M150 84Q350 34 566 96") +
        path("w-lane", "M364 176L566 122") +
        path("w-route-off", "M478 246Q430 240 368 204") + path("w-route", "M510 212L570 130") +
        controller(118, 92) + W.server(330, 184, { lit: true, flag: true, copy: true, look: 0 }) +
        W.server(600, 110, { lit: true, flag: true, copy: true, look: 1 }) +
        at(458, 150, W.boat()) + at(500, 246, W.visitor(), "w-hello") +
        W.label(118, 138, "controller") + W.label(330, 234, "n1", "agent · lookup · edge") +
        W.label(600, 160, "n2", "agent · edge") + W.label(446, 178, "hello.txt", "", "w-quiet") +
        W.label(500, 274, "visitor") + badge(424, 232, "1") + badge(534, 180, "2") };
    },
    // AI assistants: a change that needs approval goes in two calls.
    approval: function (narrow) {
      if (narrow) {
        return { box: "0 0 360 272", svg:
          path("w-route-off", "M132 106Q190 50 250 74") + path("w-route", "M136 134Q204 152 252 94") +
          path("w-lane", "M118 150L182 208") +
          controller(280, 82) + at(110, 130, W.boat()) + at(200, 226, W.visitor(), "w-hello") +
          W.label(280, 128, "controller") + W.label(96, 156, "assistant") + W.label(200, 254, "you") +
          badge(186, 72, "1") + badge(150, 180, "2") + badge(199, 133, "3") };
      }
      return { box: "30 26 660 172", svg:
        path("w-lane", "M136 132L322 130") +
        path("w-route-off", "M374 104Q470 44 570 92") + path("w-route", "M376 136Q480 196 580 126") +
        controller(602, 106) + at(350, 130, W.boat()) + at(112, 136, W.visitor(), "w-hello") +
        W.label(112, 166, "you", "approve the impact") + W.label(350, 158, "assistant", "previews, then applies") +
        W.label(602, 152, "controller", "checks every request") +
        badge(472, 70, "1") + badge(230, 131, "2") + badge(478, 164, "3") };
    }
  };
  if (W && svg && scenes[svg.getAttribute("data-scene")]) {
    var mq = window.matchMedia("(max-width:720px)");
    var draw = function () {
      var s = scenes[svg.getAttribute("data-scene")](mq.matches);
      svg.setAttribute("viewBox", s.box);
      svg.innerHTML = s.svg;
      svg.removeAttribute("hidden");
    };
    draw();
    if (mq.addEventListener) mq.addEventListener("change", draw); else mq.addListener(draw);
  }
})();
