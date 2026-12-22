// Eridian site: the screenshots page (site/screens/index.html). Marks the
// group being read in the group navigation and opens the enlarge viewer. The
// homepage and the playground have their own scripts (home.js, playground.js).
(function () {
  "use strict";

  // ---- Group navigation -------------------------------------------------------
  // The links work on their own. This only marks the group that is on screen
  // (aria-current) and keeps its link in view when the list scrolls sideways.
  var navLinks = Array.prototype.slice.call(document.querySelectorAll(".sc-nav a"));
  var groups = navLinks.map(function (a) { return document.getElementById(a.getAttribute("href").slice(1)); });
  if (navLinks.length && groups.every(Boolean)) {
    var list = navLinks[0].closest("ol"), current = -1, queued = false;
    var mark = function () {
      queued = false;
      var line = (document.querySelector(".sc-nav").getBoundingClientRect().bottom || 0) + 40, now = -1;
      groups.forEach(function (g, i) { if (g.getBoundingClientRect().top <= line) now = i; });
      if (now === current) return;
      current = now;
      navLinks.forEach(function (a, i) {
        if (i === now) a.setAttribute("aria-current", "true"); else a.removeAttribute("aria-current");
      });
      if (now >= 0 && list.scrollWidth > list.clientWidth) {
        var li = navLinks[now].parentNode;
        list.scrollLeft = li.offsetLeft - (list.clientWidth - li.offsetWidth) / 2;
      }
    };
    var later = function () { if (!queued) { queued = true; requestAnimationFrame(mark); } };
    window.addEventListener("scroll", later, { passive: true });
    window.addEventListener("resize", later);
    mark();
  }

  // ---- Screenshot zoom --------------------------------------------------------
  // Every a.zoom links to its full-size PNG, so without JavaScript (or without
  // <dialog>) the link just opens the image. With both, it opens a modal
  // viewer instead: fit-to-screen by default, "Actual size" (or a click on the
  // image) shows it 1:1 in a scrollable, keyboard-focusable stage. Previous /
  // Next and the arrow keys move within the same [data-gallery] group, Escape
  // or Close (or a click on the backdrop) closes and focus returns to the
  // thumbnail. The caption is the figure's own caption and its list of things
  // to notice.
  var zooms = Array.prototype.slice.call(document.querySelectorAll("a.zoom"));
  if (zooms.length && typeof HTMLDialogElement === "function" && HTMLDialogElement.prototype.showModal) {
    var dlg = document.createElement("dialog");
    dlg.className = "lightbox";
    dlg.setAttribute("aria-labelledby", "lb-cap");
    dlg.innerHTML =
      '<div class="lb-bar">' +
      '<span class="lb-count" id="lb-count"></span>' +
      '<button type="button" class="lb-btn" data-lb="prev">Previous</button>' +
      '<button type="button" class="lb-btn" data-lb="next">Next</button>' +
      '<button type="button" class="lb-btn" data-lb="size" aria-pressed="false">Actual size</button>' +
      '<button type="button" class="lb-btn lb-close" data-lb="close">Close</button>' +
      "</div>" +
      '<div class="lb-stage" tabindex="0" role="region" aria-label="Screenshot"><img alt=""></div>' +
      '<p class="lb-cap" id="lb-cap" aria-live="polite"></p>' +
      '<p class="lb-facts"></p>';
    document.body.appendChild(dlg);
    var lbImg = dlg.querySelector("img"), lbCap = dlg.querySelector("#lb-cap"), lbCount = dlg.querySelector("#lb-count");
    var lbFacts = dlg.querySelector(".lb-facts");
    var lbStage = dlg.querySelector(".lb-stage"), lbSize = dlg.querySelector('[data-lb="size"]');
    var group = [], at = 0, opener = null;
    var clean = function (el) { return el ? el.textContent.replace(/\s+/g, " ").trim() : ""; };

    var setActual = function (on) {
      dlg.classList.toggle("actual", on);
      lbSize.setAttribute("aria-pressed", on ? "true" : "false");
    };
    var show = function (i) {
      at = (i + group.length) % group.length;
      var a = group[at], thumb = a.querySelector("img"), fig = a.closest("figure");
      opener = a; // focus returns to the thumbnail of the image last shown
      var cap = fig && (fig.querySelector("figcaption .cap") || fig.querySelector("figcaption"));
      var sec = a.closest("section"), title = sec && sec.querySelector("h2");
      lbImg.src = thumb ? thumb.getAttribute("src") : a.getAttribute("href"); // same full-size file
      lbImg.alt = thumb ? thumb.alt : "";
      if (thumb && thumb.getAttribute("width")) { lbImg.width = +thumb.getAttribute("width"); lbImg.height = +thumb.getAttribute("height"); }
      lbCap.textContent = clean(cap);
      lbFacts.textContent = fig ? Array.prototype.map.call(fig.querySelectorAll(".facts li"), clean).join(" \u00b7 ") : "";
      lbCount.textContent = (group.length > 1 ? (at + 1) + " of " + group.length : "") + (title ? " \u00b7 " + clean(title) : "");
      lbStage.scrollTop = 0; lbStage.scrollLeft = 0;
    };
    var open = function (a) {
      var box = a.closest("[data-gallery]");
      group = zooms.filter(function (z) { return z.closest("[data-gallery]") === box; });
      dlg.classList.toggle("single", group.length < 2);
      opener = a;
      setActual(false);
      show(group.indexOf(a));
      document.documentElement.classList.add("lb-open");
      dlg.showModal();
      dlg.querySelector('[data-lb="close"]').focus();
    };

    zooms.forEach(function (a) {
      a.addEventListener("click", function (e) {
        if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
        e.preventDefault();
        open(a);
      });
    });
    dlg.addEventListener("click", function (e) {
      var b = e.target.closest("[data-lb]");
      if (e.target === dlg) { dlg.close(); return; }
      if (e.target === lbImg) { setActual(!dlg.classList.contains("actual")); return; }
      if (!b) return;
      var act = b.getAttribute("data-lb");
      if (act === "close") dlg.close();
      else if (act === "prev") show(at - 1);
      else if (act === "next") show(at + 1);
      else if (act === "size") setActual(!dlg.classList.contains("actual"));
    });
    dlg.addEventListener("keydown", function (e) {
      // At actual size the arrow keys pan the focused stage instead.
      if (e.target === lbStage && dlg.classList.contains("actual")) return;
      if (group.length < 2) return;
      if (e.key === "ArrowLeft") { e.preventDefault(); show(at - 1); }
      else if (e.key === "ArrowRight") { e.preventDefault(); show(at + 1); }
    });
    dlg.addEventListener("close", function () {
      document.documentElement.classList.remove("lb-open");
      lbImg.removeAttribute("src");
      if (opener) opener.focus();
    });
  }
})();
