"""DNS console walk (card D6) against tools/routefixture -nameservers, in headless Chrome.

    go run ./tools/routefixture -dir .fixture/d6 -port 7690 -nameservers
    python3 tools/dnswalk/walk.py [width ...]        (default 1440 1024 390)

Env: CONSOLE_URL (default http://127.0.0.1:7690), REGISTRAR (the fixture's
registrar address it prints, default 127.0.0.1:<port+14>), OUT (screenshot
directory, default .fixture/dns-shots). Each width walks the DNS page:
domains, a record with what each nameserver answers (real checks), an edit
staged and kept across switching records, review and apply, the
Nameservers, Registrar (live check) and History tabs, a domain with an
unreachable nameserver, a provider domain with proxied records, the
nameserver servers page and a server page. The first width also walks the
partial failure at the provider, the move wizard (import, nameservers,
compare, registrar, done), import and the new-domain dialog. Every screen
is saved and checked for sideways overflow; browser console errors fail the
walk. Needs the Python playwright package and google-chrome. Exit code 1
when a check fails.
"""
import json, os, re, sys, urllib.request
from playwright.sync_api import sync_playwright

BASE = os.environ.get("CONSOLE_URL", "http://127.0.0.1:7690").rstrip("/")
PORT = int(re.search(r":(\d+)$", BASE).group(1))
REGISTRAR = "http://" + os.environ.get("REGISTRAR", f"127.0.0.1:{PORT + 14}")
OUT = os.environ.get("OUT", ".fixture/dns-shots")
results = []

OVERFLOW = """() => {
  const w = document.documentElement.clientWidth, out = [];
  if (document.documentElement.scrollWidth > w) out.push('page scrolls sideways: ' + document.documentElement.scrollWidth + ' > ' + w);
  const scrolls = e => { for (let p = e.parentElement; p; p = p.parentElement) { const s = getComputedStyle(p); if (/(auto|scroll|hidden|clip)/.test(s.overflowX)) return true; } return false; };
  const root = document.querySelector('dialog[open]') || document.querySelector('main') || document.body;
  for (const e of root.querySelectorAll('*')) {
    const r = e.getBoundingClientRect();
    if (r.width && r.height && (r.right > w + 1 || r.left < -1) && !scrolls(e)) out.push(e.tagName + '.' + e.className + ' ' + Math.round(r.left) + '..' + Math.round(r.right));
  }
  return out.slice(0, 6);
}"""

# Controls without an accessible name (buttons, links, inputs, selects).
UNNAMED = """() => {
  const out = [];
  for (const e of document.querySelectorAll('main button, main a[href], main input:not([type=hidden]), main select, main textarea, dialog[open] button, dialog[open] input, dialog[open] select, dialog[open] textarea')) {
    if (!e.getClientRects().length) continue;
    const label = e.getAttribute('aria-label') || e.labels?.[0]?.textContent || e.textContent || e.getAttribute('placeholder') || e.title;
    if (!label || !label.trim()) out.push(e.outerHTML.slice(0, 80));
  }
  return out.slice(0, 5);
}"""


def check(name, ok, detail=""):
    results.append({"check": name, "status": "PASS" if ok else "FAIL", "detail": detail})
    print(("PASS " if ok else "FAIL ") + name + ("" if ok else f" -- {detail}"), flush=True)


def post(url):
    req = urllib.request.Request(url, method="POST")
    with urllib.request.urlopen(req, timeout=5) as r:
        return r.read().decode()


class Walk:
    def __init__(self, page, width):
        self.p, self.w, self.n = page, width, 0
        self.phone = width <= 900

    def shot(self, name):
        self.p.wait_for_timeout(500)
        self.n += 1
        self.p.screenshot(path=f"{OUT}/{self.w}-{self.n:02d}-{name}.png")
        o = self.p.evaluate(OVERFLOW)
        check(f"{self.w} {name}: no sideways overflow", not o, "; ".join(o))
        u = self.p.evaluate(UNNAMED)
        check(f"{self.w} {name}: every control has a name", not u, "; ".join(u))

    def domain(self, name):
        if self.phone and self.p.get_by_role("link", name=re.compile("All domains")).count():
            self.p.get_by_role("link", name=re.compile("All domains")).first.click()
        picker = self.p.locator("#dns-domain-pick")
        if picker.count():  # narrow desktop and tablet: one searchable picker
            picker.click()
            picker.fill(name)
            self.p.get_by_role("option", name=re.compile("^" + re.escape(name))).first.click()
        else:
            self.p.get_by_role("navigation", name="Domains").get_by_role("link", name=re.compile("^" + re.escape(name))).first.click()
        self.p.wait_for_timeout(800)

    def record(self, label):
        self.p.get_by_role("option", name=re.compile(label)).first.click()
        self.p.wait_for_timeout(600)

    def back_to_list(self):
        if self.phone:
            self.p.get_by_role("button", name=re.compile("All records")).first.click()
            self.p.wait_for_timeout(400)

    def tab(self, name):
        self.p.get_by_role("tab", name=name).click()
        self.p.wait_for_timeout(900)

    def wait_answers(self):
        panel = self.p.get_by_role("region", name="Answers right now")
        panel.wait_for()
        self.p.wait_for_function("() => !document.querySelector('[aria-label=\"Answers right now\"][aria-busy=true]')", timeout=20000)
        return panel.inner_text()

    def run(self, first):
        p = self.p
        self.shot("dns-page")
        self.domain("eridian-demo.test")
        self.shot("domain-records")
        # A record and its real answers.
        self.record(r"^A status\.")
        text = self.wait_answers()
        check(f"{self.w} answers come from both nameservers", text.count("Answers the saved value") == 2, text[:300])
        check(f"{self.w} answers never invent a result", "Correct" not in text, text[:200])
        self.shot("record-answers")
        # Typed text survives switching records.
        addr = p.get_by_label("Address", exact=True).first
        value = f"203.0.113.{100 + self.w % 97}"
        addr.fill(value)
        self.back_to_list()
        self.record(r"^MX ")
        self.back_to_list()
        self.record(r"^A status\.")
        check(f"{self.w} typed text kept across records", p.get_by_label("Address", exact=True).first.input_value() == value)
        p.get_by_role("button", name="Keep this change").click()
        p.wait_for_timeout(400)
        self.back_to_list()
        if not self.phone:
            # Arrow keys move through the list.
            box = p.get_by_role("listbox", name=re.compile("Records of"))
            box.focus()
            before = box.locator("[role=option][aria-selected=true]").inner_text()
            p.keyboard.press("ArrowDown")
            p.wait_for_timeout(400)
            after = box.locator("[role=option][aria-selected=true]").inner_text()
            check(f"{self.w} arrow keys move the selection", before != after, f"{before!r} -> {after!r}")
        self.shot("staged")
        p.get_by_role("button", name="Review and apply").click()
        p.get_by_role("dialog").get_by_text(value).first.wait_for()
        self.shot("review")
        p.get_by_role("dialog").get_by_role("button", name="Apply").click()
        p.get_by_text("Applied.").wait_for(timeout=15000)
        self.shot("applied")
        p.get_by_role("button", name="Done").click()
        if self.phone:
            p.get_by_role("button", name=re.compile("All records")).first.click() if p.get_by_role("button", name=re.compile("All records")).count() else None
        # Nameservers, Registrar (live check), History.
        self.tab("Nameservers")
        self.shot("tab-nameservers")
        self.tab("Registrar")
        if p.get_by_role("button", name="Check now").count():
            p.get_by_role("button", name="Check now").click()
            p.wait_for_timeout(2500)
        check(f"{self.w} registrar lists glue with copy buttons", p.get_by_role("button", name=re.compile("^Copy address")).count() >= 2)
        self.shot("tab-registrar")
        self.tab("History")
        self.shot("tab-history")
        # A domain with an unreachable third nameserver.
        self.domain("shop.test")
        self.record(r"^A shop\.test")
        text = self.wait_answers()
        check(f"{self.w} an unreachable nameserver says so", "Unreachable" in text, text[:300])
        self.shot("record-unreachable")
        self.back_to_list()
        # A provider domain: proxied and DNS-only in the list, owners shown.
        self.domain("route.test")
        check(f"{self.w} proxied state in the list", p.get_by_role("option", name=re.compile("Proxied")).count() >= 1 and p.get_by_role("option", name=re.compile("DNS only")).count() >= 1)
        check(f"{self.w} owner of locked records in the list", p.get_by_role("option", name=re.compile("Zone ")).count() >= 1)
        self.shot("provider-domain")
        if first:
            self.partial()
            self.imports()
        # Nameserver servers and a server page.
        p.goto(BASE + "/dns/servers")
        p.wait_for_timeout(1500)
        self.shot("nameserver-servers")
        ns = p.request.get(BASE + "/api/v1/dns/nameservers").json()["items"]
        sfo = next(s for s in ns if s["node_name"] == "sfo-edge-01")
        p.goto(BASE + "/servers/nodes/" + sfo["node_id"])
        p.locator("#area-nameserver").wait_for(timeout=15000)
        p.locator("#area-nameserver").scroll_into_view_if_needed()
        self.shot("server-page-nameserver")
        if first:
            self.move()
            self.new_domain()

    def partial(self):
        """Two changes at the provider; another client changes the second one meanwhile."""
        p = self.p
        self.record(r"^A mail\.route")
        p.get_by_label("Address", exact=True).first.fill("203.0.113.26")
        p.get_by_role("button", name="Keep this change").click()
        self.back_to_list()
        p.get_by_role("button", name="Add record").first.click()
        p.get_by_label("Type", exact=True).select_option("TXT")
        p.get_by_label("Name", exact=True).fill("@")
        p.get_by_label("Text", exact=True).fill("hello from the walk")
        p.get_by_role("button", name="Add to changes").click()
        self.back_to_list()
        post(REGISTRAR + "/provider/concurrent?name=mail.route.test&type=A&value=203.0.113.27")
        p.get_by_role("button", name="Review and apply").click()
        p.get_by_role("dialog").get_by_role("button", name="Apply").wait_for()
        p.wait_for_timeout(500)
        p.get_by_role("dialog").get_by_role("button", name="Apply").click()
        p.get_by_text(re.compile("changes were applied at the provider")).wait_for(timeout=20000)
        check(f"{self.w} partial failure screen", p.get_by_role("dialog").get_by_text("Failed").count() >= 1)
        self.shot("partial-failure")
        p.get_by_role("button", name="Back to the records").click()
        p.wait_for_timeout(600)
        self.shot("partial-failure-after")
        p.get_by_role("button", name="Discard").click() if False else None

    def imports(self):
        p = self.p
        self.domain("eridian-demo.test")
        p.get_by_text("More", exact=True).first.click()
        p.get_by_role("button", name=re.compile("Import zone file")).click()
        p.get_by_label("Zone file text").fill("$ORIGIN eridian-demo.test.\n$TTL 1h\nshop 300 IN A 203.0.113.60\nblog IN CNAME shop\nold IN HINFO \"x\" \"y\"\n")
        p.get_by_role("dialog").get_by_role("button", name="Preview").click()
        p.get_by_role("dialog").get_by_text("Left out").wait_for()
        self.shot("import-preview")
        p.get_by_role("dialog").get_by_role("button", name="Apply import").click()
        p.get_by_text(re.compile("Imported")).wait_for()
        self.shot("import-done")
        p.get_by_role("button", name="Done").click()

    def move(self):
        p = self.p
        p.goto(BASE + "/dns/move")
        p.wait_for_timeout(1200)
        if p.get_by_role("button", name="Start over").count():
            p.get_by_role("button", name="Start over").click()
        p.get_by_label("Domain", exact=True).fill("example.net")
        box = p.get_by_label("Current DNS provider")
        box.click()
        box.fill("cloudflare-legacy")
        p.get_by_role("option", name=re.compile("cloudflare-legacy")).first.click()
        self.shot("move-1-source")
        p.get_by_role("button", name="Read records").click()
        p.get_by_text(re.compile("lose Cloudflare proxying")).wait_for(timeout=20000)
        check(f"{self.w} move warns per record that loses proxying", p.get_by_text(re.compile("^www\\.example\\.net CNAME")).count() >= 1)
        self.shot("move-1-records")
        p.get_by_role("button", name="Copy the records").click()
        p.get_by_label("Nameservers", exact=True).wait_for()
        for s in ("sfo-edge-01", "lax-edge-01"):
            box = p.get_by_label("Nameservers", exact=True)
            box.click()
            box.fill(s)
            p.get_by_role("option", name=re.compile(s)).first.click()
        self.shot("move-2-nameservers")
        # Leave and resume.
        p.goto(BASE + "/dns")
        p.wait_for_timeout(800)
        p.goto(BASE + "/dns/move")
        p.get_by_role("heading", name=re.compile("Continue moving example.net")).wait_for()
        self.shot("move-resume")
        p.get_by_role("button", name="Continue").click()
        for s in ("sfo-edge-01", "lax-edge-01"):
            box = p.get_by_label("Nameservers", exact=True)
            box.click()
            box.fill(s)
            p.get_by_role("option", name=re.compile(s)).first.click()
        p.get_by_role("button", name="Continue").click()
        p.get_by_text(re.compile("Ready to move|\\d+ differences?$")).first.wait_for(timeout=40000)
        self.shot("move-3-compare")
        p.get_by_role("button", name="Continue").click()
        p.get_by_role("button", name="Check now").click()
        p.wait_for_timeout(3000)
        self.shot("move-4-registrar-before")
        post(REGISTRAR + "/registrar?domain=example.net&ns=ns1.eridian-demo.test,ns2.eridian-demo.test")
        p.get_by_role("button", name="Check now").click()
        p.get_by_role("heading", name=re.compile("is on your servers")).wait_for(timeout=20000)
        self.shot("move-5-done")

    def new_domain(self):
        p = self.p
        p.goto(BASE + "/dns/new")
        p.get_by_label("Domain", exact=True).wait_for()
        p.get_by_label("Domain", exact=True).fill("walk-new.test")
        box = p.get_by_label("Nameservers", exact=True)
        box.click()
        box.fill("sfo-edge-01")
        p.get_by_role("option", name=re.compile("sfo-edge-01")).first.click()
        self.shot("new-domain")
        p.get_by_role("dialog").get_by_role("button", name="Add domain").click()
        p.get_by_role("heading", name="walk-new.test").wait_for()
        self.shot("new-domain-created")


def main():
    os.makedirs(OUT, exist_ok=True)
    widths = [int(a) for a in sys.argv[1:]] or [1440, 1024, 390]
    with sync_playwright() as pw:
        b = pw.chromium.launch(channel="chrome", headless=True)
        for i, w in enumerate(widths):
            design = os.environ.get("DESIGN_URL")  # previews/dns-editor/index.html served over http
            if design:
                # The chosen mockup (design C) at the same width, for a side-by-side look.
                dctx = b.new_context(viewport={"width": w, "height": 900 if w > 600 else 844})
                dp = dctx.new_page()
                dp.goto(design)
                dp.get_by_role("button", name="Design C").click()
                dp.wait_for_timeout(300)
                dp.screenshot(path=f"{OUT}/{w}-00-design-c.png")
                dctx.close()
            ctx = b.new_context(viewport={"width": w, "height": 900 if w > 600 else 844})
            page = ctx.new_page()
            page.set_default_timeout(10000)
            errs = []
            page.on("console", lambda m: errs.append(f"{m.type}: {m.text}") if m.type in ("error", "warning") else None)
            page.on("pageerror", lambda e: errs.append(f"exception: {e}"))
            page.goto(BASE + "/dns")
            page.get_by_label("Email").fill("owner@route.test")
            page.get_by_label("Password").fill("route-fixture-password")
            page.get_by_role("button", name="Sign in").click()
            page.wait_for_timeout(2000)
            k = Walk(page, w)
            try:
                k.run(i == 0)
            except Exception as e:
                page.screenshot(path=f"{OUT}/{w}-stopped.png")
                check(f"{w}: walk completed", False, f"after screen {k.n}: {str(e)[:500]}")
            # Expected on purpose: the session probe before sign-in (401), the
            # provider refusal of the partial failure (409/412), and the leave
            # guard asking before page.goto leaves unsaved changes (Chrome
            # blocks that prompt without a user gesture and logs it).
            real = [e for e in errs if not re.search(r"status of (401|409|412)|beforeunload", e)]
            check(f"{w}: no browser console errors", not real, "; ".join(real[:4]))
            ctx.close()
        b.close()
    with open(os.path.join(OUT, "results.json"), "w") as f:
        json.dump(results, f, indent=2)
    fails = [r for r in results if r["status"] == "FAIL"]
    print(f"\n{len(results) - len(fails)} passed, {len(fails)} failed")
    sys.exit(1 if fails else 0)


if __name__ == "__main__":
    main()
