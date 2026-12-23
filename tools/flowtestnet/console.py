"""Console walk (flow 12) against tools/routefixture, in headless Chrome.

    go run ./tools/routefixture -dir .fixture/console -proxy -port 7770
    python3 tools/flowtestnet/console.py [width ...]        (default 1280 375)

A fixture on another port: set ROUTEFIXTURE_PORT to its -port (the console,
first edge and origin follow from it). A console served from another local
address than the fixture's controller (the edge feature mock, web/mock):
set CONSOLE_URL to it.
At each width: publish a share and a proxy service from scratch, create a
zone, run a URL test, purge with a dry run, roll out a draft, roll it back
and drain a server. Every step saves a screenshot under .fixture/shots and
checks horizontal overflow and browser console errors. Needs the Python
playwright package and google-chrome. Exit code 1 when a check fails.
"""
import json, os, re, sys, time, urllib.request, urllib.error
from playwright.sync_api import sync_playwright

PORT = int(os.environ.get("ROUTEFIXTURE_PORT", "7770"))  # routefixture -port: console, +3 first edge, +10 origin
BASE, ORIGIN = os.environ.get("CONSOLE_URL", f"http://127.0.0.1:{PORT}").rstrip("/"), f"http://127.0.0.1:{PORT + 10}"
EDGE1 = f"http://127.0.0.1:{PORT + 3}"
OUT = ".fixture/shots"
results, console = [], []

OVERFLOW = """() => {
  const w = document.documentElement.clientWidth, out = [];
  if (document.documentElement.scrollWidth > w) out.push('page scrolls sideways: ' + document.documentElement.scrollWidth + ' > ' + w);
  const scrolls = e => { for (let p = e.parentElement; p; p = p.parentElement) { const s = getComputedStyle(p); if (/(auto|scroll|hidden|clip)/.test(s.overflowX)) return true; } return false; };
  const root = document.querySelector('dialog[open]') || document.querySelector('main') || document.body;
  for (const e of root.querySelectorAll('*')) {
    const r = e.getBoundingClientRect();
    if (r.width && r.height && (r.right > w + 1 || r.left < -1) && !scrolls(e)) out.push(e.tagName + '.' + e.className + ' ' + Math.round(r.left) + '..' + Math.round(r.right));
    if (/^(BUTTON|A|LABEL|TH|TD|H1|H2|H3)$/.test(e.tagName) && e.scrollWidth > e.clientWidth + 2 && e.clientWidth > 2 /* not screen-reader only */ && getComputedStyle(e).overflowX === 'hidden' && getComputedStyle(e).textOverflow !== 'ellipsis') out.push('clipped text: ' + e.textContent.slice(0, 40));
  }
  return out.slice(0, 6);
}"""


def check(name, ok, evidence=""):
    results.append({"name": name, "status": "PASS" if ok else "FAIL", "evidence": str(evidence)[:600]})
    print(f"{'PASS' if ok else 'FAIL'} 12 {name} | {str(evidence)[:600]}", flush=True)


def edge(host, path, addr=EDGE1):
    try:
        with urllib.request.urlopen(urllib.request.Request(addr + path, headers={"Host": host}), timeout=5) as r:
            return r.status, r.read(200).decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read(200).decode()


class Walk:
    def __init__(self, page, width):
        self.p, self.w, self.n = page, width, 0
        self.overflow = []

    def shot(self, name):
        self.p.wait_for_timeout(400)
        self.n += 1
        self.p.screenshot(path=f"{OUT}/{self.w}-{self.n:02d}-{name}.png", full_page=True)
        for o in self.p.evaluate(OVERFLOW):
            self.overflow.append(f"{name}: {o}")

    def top(self):
        d = self.p.locator("dialog[open], [role=dialog]")
        return d.last if d.count() else self.p.locator("main")

    def fill(self, label, value):
        self.top().get_by_label(label, exact=True).first.fill(value)

    def pick(self, label, *options):
        for o in options:
            box = self.top().get_by_label(label, exact=True).first
            box.click()
            box.fill(o)
            self.p.get_by_role("option", name=re.compile(re.escape(o))).first.click()

    def press(self, name, exact=True):
        self.top().get_by_role("button", name=name, exact=exact).first.click()
        self.p.wait_for_timeout(300)

    def text(self):
        return self.top().inner_text()

    def go(self, path):
        self.p.goto(BASE + path)
        self.p.wait_for_timeout(1200)

    def publish(self, name, domain, origin):
        self.go("/delivery")
        self.p.get_by_role("button", name="+ Create service").click()
        self.shot(f"{name.split(chr(45))[0]}-step1-empty")
        self.fill("Service name", name)
        self.fill("Domains", domain)
        self.press("Continue")
        origin()
        self.shot(f"{name.split(chr(45))[0]}-step2")
        self.press("Continue")
        self.pick("Target sites", "SFO", "LAX")
        self.shot(f"{name.split(chr(45))[0]}-step3")
        self.press("Review and publish")
        self.shot(f"{name.split(chr(45))[0]}-review")
        self.press("Publish")
        self.p.wait_for_timeout(1200)

    def share_origin(self):
        self.pick("Share", "web-assets")
        self.fill("Index document", "index.html")

    def proxy_origin(self, url=ORIGIN):
        self.top().get_by_label("Origin type", exact=True).select_option("proxy")
        self.fill("Name", "origin")
        self.fill("Base URL", url)
        self.top().get_by_label("Cache responses on edges").check()

    def run(self):
        w, p = self.w, self.p
        tag = f"{w}-{int(time.time()) % 100000}"  # unique, so the walk can run again on one fixture
        share, proxy = f"share-{tag}", f"proxy-{tag}"
        sd, pd = f"{share}.route.test", f"{proxy}.route.test"

        # Publish a share service.
        self.publish(share, sd, self.share_origin)
        self.shot("share-published")
        t = p.locator("main").inner_text()
        ok = p.url.find("svc_") > 0 and sd in t
        for _ in range(20):
            got = edge(sd, "/index.html")
            if got[0] == 200:
                break
            time.sleep(0.5)
        check(f"{w}: publish a share service; the edge serves it", ok and got[0] == 200, f"{p.url} edge {got}")
        p.wait_for_timeout(1500)
        kpi = p.locator("main").inner_text()
        m = re.search(r"READY EDGES\s*\n\s*(\d+ / \d+)", kpi, re.I)
        # Three edges are in SFO and LAX; two servers there are lookups.
        check(f"{w}: 'Ready edges' counts edges only", bool(m) and m.group(1).endswith("/ 3"), f"shows {m and m.group(1)}; SFO and LAX have 3 edges and 2 lookups")

        # Server refusals must land on the field and leave the form usable.
        self.publish(proxy, "media.route.test", self.proxy_origin)
        self.shot("proxy-domain-taken")
        t = self.text()
        check(f"{w}: a domain in use is refused with a message in the dialog", re.search(r"media\.route\.test.*(already|used|in use)|already.*media", t, re.I | re.S) is not None, re.sub(r"\s+", " ", t)[:400])
        seen = p.evaluate("""() => {
          const d = [...document.querySelectorAll('dialog[open], [role=dialog]')].pop();
          const m = [...d.querySelectorAll('*')].filter(e => !e.children.length || e.tagName === 'P').find(e => /already bound/.test(e.textContent));
          if (!m) return 'no message';
          const r = m.getBoundingClientRect(), top = document.elementFromPoint(r.left + 5, r.top + 5);
          return top && (m.contains(top) || top.contains(m)) && r.bottom <= innerHeight ? 'visible' : 'not visible without scrolling (y ' + Math.round(r.top) + ' of ' + innerHeight + ')';
        }""")
        marked = self.top().get_by_label("Domains", exact=True).first.get_attribute("aria-invalid") if self.top().get_by_label("Domains", exact=True).count() else None
        check(f"{w}: the refusal is visible and marks the Domains field", seen == "visible" and marked == "true", f"message {seen}; Domains aria-invalid={marked}")
        self.publish_retry(proxy, pd)
        for _ in range(20):
            got = edge(pd, "/hello.txt")
            if got[0] == 200:
                break
            time.sleep(0.5)
        self.shot("proxy-published")
        svc = re.search(r"svc_[0-9a-z]{26}", p.url)
        check(f"{w}: publish a proxy service; the edge serves it", bool(svc) and got[0] == 200, f"{p.url} edge {got}")
        svc = svc.group(0) if svc else ""

        # Zone.
        self.go("/zones#zones")
        self.shot("zones")
        p.get_by_role("button", name="+ Add zone route").click()
        host = f"sfo.z{tag}.route.test"
        self.pick("Service", proxy)
        self.pick("Site", "SFO")
        self.fill("Zone hostname", host)
        self.fill("Edge domain", f"z{tag}.route.test")
        self.pick("Lookup servers", "sfo-lookup-01", "sfo-lookup-02")
        self.pick("Fallback zone", "LAX")
        self.shot("zone-form")
        self.top().get_by_role("button", name=re.compile("Review")).last.click()
        self.shot("zone-review")
        self.press("Create zone")
        p.wait_for_timeout(1500)
        self.shot("zone-created")
        check(f"{w}: create a zone", host in p.locator("main").inner_text(), host)
        box = p.get_by_role("link", name=re.compile("^Test a URL on")).first.bounding_box()
        check(f"{w}: the zone row's Test and Edit actions are on screen", bool(box) and box["x"] + box["width"] <= w, f"Test button at x {box and round(box['x'])} of {w}")

        # URL test.
        self.go("/zones#test")
        self.fill("Request URL", f"http://{host}/hello.txt?a=1")
        for _ in range(12):
            self.press("Run test")
            p.wait_for_timeout(1500)
            t = p.locator("main").inner_text()
            if "Served" in t:
                break
            p.wait_for_timeout(1500)
        self.shot("url-test")
        check(f"{w}: URL test shows lookup, candidates and the served answer", all(x in t for x in ("Served", "Zone lookup", "Candidates", "Final response")) and "origin copy of /hello.txt" in t,
              re.sub(r"\s+", " ", t)[-300:])
        check(f"{w}: the page shows no error for a proxy zone that works", "lists no files yet" not in t, re.findall(r"[^\n]*lists no files yet[^\n]*", t))
        self.fill("Request URL", "http://nobody.route.test/x")
        self.press("Run test")
        self.shot("url-test-unknown-host")
        t = p.locator("main").inner_text()
        check(f"{w}: URL test of an unknown host explains itself", re.search(r"no zone|not a zone|unknown|zone hostname", t, re.I) is not None, re.findall(r"[^\n]*(?:zone hostname|no zone)[^\n]*", t, re.I)[:3])

        # Purge with dry run.
        before = edge(pd, "/hello.txt")
        self.go(f"/delivery?service={svc}")
        self.go(f"/delivery")
        p.get_by_role("button", name=f"Purge cache of {proxy}").click()
        p.wait_for_timeout(800)
        self.shot("purge-dialog")
        d = self.top()
        self.fill("Paths", "/hello.txt")
        self.press("Preview purge")
        p.wait_for_timeout(1200)
        self.shot("purge-preview")
        t = self.text()
        dry = edge(pd, "/hello.txt")
        btn = d.get_by_role("button", name=re.compile(r"^(Purge|Confirm)")).last
        label = btn.inner_text() if btn.count() else ""
        check(f"{w}: purge dry run says what is affected and changes nothing", dry == before and label != "", f"edge before {before} after dry run {dry}; {re.sub(chr(92) + 's+', ' ', t)[:300]}")
        btn.click()
        p.wait_for_timeout(1500)
        self.shot("purge-done")
        for _ in range(20):
            after = edge(pd, "/hello.txt")
            if after != before:
                break
            time.sleep(0.5)
        check(f"{w}: purge removes the object from the edge", after[0] == 200 and after != before, f"before {before} after {after}")
        p.keyboard.press("Escape")

        # Roll out a draft, then roll back.
        self.go(f"/delivery?service={svc}")
        p.wait_for_timeout(800)
        if not p.get_by_role("button", name=re.compile("Edit .* through a rollout")).count():
            p.goto(BASE + "/delivery")
            p.wait_for_timeout(1000)
            p.get_by_role("link", name=re.compile(re.escape(pd))).first.click()
            p.wait_for_timeout(1000)
        p.get_by_role("button", name=re.compile("Edit .* through a rollout")).click()
        p.wait_for_timeout(1500)
        self.shot("draft-new")
        p.locator("main").get_by_label("Path prefix", exact=True).first.fill("/v2/")
        p.locator("main").get_by_role("button", name=re.compile("^Save")).first.click()
        p.wait_for_timeout(1500)
        self.shot("draft-saved")
        # The plan orders servers by node ID, which differs in every fixture, and the default
        # plan releases one server first. Name the edge the checks ask (sfo-edge-01) as the
        # stage 1 canary, as an operator would, so the walk does not depend on the IDs.
        self.pick("Stage 1 canary servers", "sfo-edge-01")
        p.wait_for_timeout(800)
        self.shot("rollout-plan")
        p.locator("main").get_by_role("button", name="Start rollout").click()
        p.wait_for_timeout(3000)
        self.shot("rollout-running")
        for _ in range(30):
            v2 = edge(pd, "/v2/hello.txt")
            if v2[0] == 200:
                break
            time.sleep(1)
        check(f"{w}: roll out a draft; the edge serves the new revision", v2[0] == 200 and edge(pd, "/hello.txt")[0] == 404, f"/v2/hello.txt {v2}")
        p.wait_for_timeout(1000)
        t = p.locator("main").inner_text()
        back = p.locator("main").get_by_role("button", name=re.compile("^Roll back"))
        check(f"{w}: the rollout page offers a roll back", back.count() > 0, re.findall(r"[^\n]*(?:tage|omplete|roll)[^\n]*", t, re.I)[:6])
        if back.count():
            back.first.click()
            p.wait_for_timeout(400)
            self.shot("rollback-confirm")
            p.get_by_role("button", name=re.compile(r"^(Confirm|Yes|Roll back)")).last.click()
            for _ in range(20):
                v1 = edge(pd, "/hello.txt")
                if v1[0] == 200:
                    break
                time.sleep(1)
            p.wait_for_timeout(1000)
            self.shot("rolled-back")
            check(f"{w}: roll back restores the previous revision on the edge", v1[0] == 200 and edge(pd, "/v2/hello.txt")[1].find("copy of /v2/") >= 0, f"/hello.txt {v1}")
            t = p.locator("main").inner_text()
            line = re.search(r"Current stage[^\n]*", t)
            check(f"{w}: after a roll back at stage 1 the page does not claim every stage was released", "all released" not in t, line and line.group(0))

        # Drain a server and release it.
        self.go("/servers")
        self.shot("servers")
        p.get_by_role("link", name="sfo-edge-01").first.click()
        p.wait_for_timeout(1200)
        self.shot("server")
        p.locator("main").get_by_role("button", name="Drain", exact=True).click()
        self.shot("drain-review")
        self.press("Drain server")
        p.wait_for_timeout(2000)
        self.shot("draining")
        t = p.locator("main").inner_text()
        # A draining edge keeps serving clients already sent to it for 10 seconds, then refuses.
        early = edge(pd, "/hello.txt")
        for _ in range(20):
            got = edge(pd, "/hello.txt")
            if got[0] == 503:
                break
            time.sleep(1)
        p.wait_for_timeout(500)
        self.shot("drained")
        check(f"{w}: drain a server; the console and the edge agree", early[0] == 200 and got[0] == 503 and re.search("drain", t, re.I) is not None,
              f"edge right after the drain {early}, after the 10 s window {got}")
        p.locator("main").get_by_role("button", name="Release for delivery").click()
        self.shot("release-review")
        self.press("Release for delivery")
        p.wait_for_timeout(2000)
        self.shot("released")
        got = edge(pd, "/hello.txt")
        check(f"{w}: release the server; the edge serves again", got[0] == 200, f"edge {got}")
        check(f"{w}: no layout overflow in {self.n} screens", not self.overflow, self.overflow[:8])

    def protect(self):
        """Edge features against the real endpoints (EDGE_WALK=real; fixture -proxy -geo): a signing
        key shown once, the protected badge, Create link, Check a request, the country database,
        the access log, and the confirmation for removing a protection. The edge is asked too."""
        w, p = self.w, self.p
        self.overflow, first = [], self.n
        tag = f"{w}-{int(time.time()) % 100000}"
        name, dom = f"priv-{tag}", f"priv-{tag}.route.test"
        sec = lambda root, title: root.locator("details.eg-section > summary", has_text=re.compile("^" + title)).first.click()
        flat = lambda t: re.sub(r"\s+", " ", t)

        # Publish with signed links and a blocked address; the key is made in the dialog.
        self.go("/delivery")
        p.get_by_role("button", name="+ Create service").click()
        self.fill("Service name", name)
        self.fill("Domains", dom)
        self.press("Continue")
        self.proxy_origin()
        d = self.top()
        sec(d, "Access")
        d.get_by_label("Serve only links signed with a key").check()
        self.press("Create a key")
        self.fill("Key name", f"key {tag}")
        self.fill("Your password", "route-fixture-password")
        self.press("Create key")
        p.wait_for_timeout(1500)
        shown = self.top().locator("code.eg-key")
        key = shown.inner_text().strip() if shown.count() else ""
        self.shot("key-once")
        check(f"{w}: a signing key is stored and shown once", re.fullmatch(r"[A-Za-z0-9_-]{43}", key) is not None and "shown only now" in self.text(), flat(self.text())[:200].replace(key, "<key>"))
        self.top().get_by_label("I saved the key").check()
        self.press("Done")
        d = self.top()
        d.get_by_role("button", name="Block an address").click()
        d.get_by_label("Blocked address 1", exact=True).fill("203.0.113.0/24")
        self.shot("access-filled")
        self.press("Continue")
        self.pick("Target sites", "SFO", "LAX")
        self.press("Review and publish")
        self.shot("protected-review")
        self.press("Publish")
        p.wait_for_timeout(2500)
        self.shot("protected-published")
        t = p.locator("main").inner_text()
        svc = re.search(r"svc_[0-9a-z]{26}", p.url)
        check(f"{w}: a service with signed links is published and marked protected", bool(svc) and "Protected" in t and p.get_by_role("button", name="Create link").count() == 1,
              f"{p.url} {flat(self.text())[-300:] if not svc else ''}")
        svc = svc.group(0) if svc else ""
        for _ in range(40):
            got = edge(dom, "/hello.txt")
            if got[0] == 403:
                break
            time.sleep(0.5)
        check(f"{w}: the edge refuses a request without a signature", got[0] == 403, got)

        # Create link: the edge serves it.
        p.get_by_role("button", name="Create link").click()
        self.fill("Path of the file", "/hello.txt")
        self.press("Create link")
        p.wait_for_timeout(1500)
        out = self.top().locator("code.eg-key")
        url = out.inner_text().strip() if out.count() else ""
        self.shot("link")
        got = (0, "")
        for _ in range(20):
            if dom not in url:
                break
            got = edge(dom, url.split(dom, 1)[1])
            if got[0] == 200:
                break
            time.sleep(0.5)
        check(f"{w}: Create link gives a link the edge serves", got[0] == 200, f"{re.sub(r'eri_sig=[^&]+', 'eri_sig=<sig>', url)} edge {got} {flat(self.text())[-200:] if not url else ''}")
        p.keyboard.press("Escape")

        # Check a request: the signed link from an allowed and from a blocked address.
        p.get_by_role("button", name="Check a request").click()
        self.fill("Address to check", url or f"http://{dom}/hello.txt")
        self.fill("Visitor address", "198.51.100.7")
        self.press("Check")
        p.wait_for_timeout(1200)
        ok = flat(self.top().locator(".eg-result").inner_text())
        self.shot("check-allowed")
        self.fill("Visitor address", "203.0.113.9")
        self.press("Check")
        p.wait_for_timeout(1200)
        no = flat(self.top().locator(".eg-result").inner_text())
        self.shot("check-blocked")
        check(f"{w}: Check a request passes the signed link and stops a blocked address", "would answer 200" in ok and "would answer 403" in no and "Stopped here" in no, f"allowed: {ok[:260]} || blocked: {no[:260]}")
        p.keyboard.press("Escape")

        # The draft comes back with a field this controller does not know, as one written by a newer controller
        # would (the list answer is changed on its way to the browser; the saves below are the real server's).
        def newer(route):
            r = route.fetch()
            try:
                body = r.json()
                for x in body.get("items", []):
                    x["spec"]["zz_from_newer"] = {"on": True}
                route.fulfill(response=r, json=body)
            except Exception:
                route.fulfill(response=r)

        puts = []
        on_put = lambda r: puts.append((r.status, "strict=1" in r.url)) if r.request.method == "PUT" and "/api/v1/drafts/" in r.url else None
        p.on("response", on_put)
        p.route(re.compile(r"/api/v1/drafts\?"), newer)
        p.get_by_role("button", name=re.compile("Edit .* through a rollout")).click()
        p.wait_for_timeout(1500)
        p.unroute(re.compile(r"/api/v1/drafts\?"))
        m = p.locator("main")
        self.shot("editor-sections-closed")
        m.get_by_role("button", name=re.compile("^Save")).first.click()
        p.wait_for_timeout(2500)
        t = m.inner_text()
        check(f"{w}: a field the controller itself sent does not block saving: refused with strict, then saved without", puts == [(400, True), (200, False)] and m.locator(".form-error").count() == 0,
              f"PUT (status, strict): {puts}; preview: {re.findall(r'[^\n]*zz_from_newer[^\n]*', t)[:2]}")

        # Each section open, for review; then a country rule and logs: the preview waits for the country database.
        for title in ("Delivery", "Access", "Path rules", "Logs"):
            s = m.locator("details.eg-section > summary", has_text=re.compile("^" + title)).first
            s.click()
            p.wait_for_timeout(250)
            s.scroll_into_view_if_needed()
            p.evaluate("window.scrollBy(0, -70)")
            p.wait_for_timeout(150)
            p.screenshot(path=f"{OUT}/{w}-editor-{title.lower().replace(' ', '-')}-open.png")
        m.get_by_label("Visitors by country", exact=True).select_option("deny")
        self.pick("Countries", "Japan")
        m.get_by_label("Write an access log on each server").check()
        m.get_by_role("button", name=re.compile("^Save")).first.click()
        p.wait_for_timeout(2500)
        self.shot("draft-countries")
        t = m.inner_text()
        seen = re.findall(r"[^\n]*country database[^\n]*", t)
        notes = [flat(x.inner_text()) for x in m.locator("details.eg-section .eg-notes li").all()]
        check(f"{w}: the draft's preview problems show in their section", len(notes) > 0, notes[:6])
        ready = False
        for _ in range(40):
            b = m.get_by_role("button", name="Start rollout")
            if b.count() and b.is_enabled():
                ready = True
                break
            p.wait_for_timeout(3000)
            p.reload()
            p.wait_for_timeout(1500)
        plan = m.get_by_label("Plan", exact=True).input_value() if m.get_by_label("Plan", exact=True).count() else ""
        t = m.inner_text()
        self.shot("draft-ready")
        check(f"{w}: the country database is named while it loads, then the draft can roll out all at once", ready and plan == "all" and "complete only when the rollout is complete" in t,
              f"while loading: {seen[:2]}; plan {plan}; problems now: {re.findall(r'(?:error|warning) [^\n]*', t)[:6]}")
        m.get_by_role("button", name="Start rollout").click()
        p.wait_for_timeout(5000)
        self.shot("rollout-protect")
        q = url.split(dom, 1)[1] if dom in url else "/hello.txt"
        for _ in range(30):
            got = edge(dom, q)
            if got[0] == 200:
                break
            time.sleep(1)
        edge(dom, "/hello.txt")
        edge(dom, q)

        # Access log: read from the edge that was asked.
        self.go(f"/delivery?service={svc}")
        p.get_by_role("button", name="Access log").click()
        p.wait_for_timeout(2500)
        states = flat(self.top().locator(".eg-nodes").inner_text()) if self.top().locator(".eg-nodes").count() else flat(self.text())[:300]
        t = ""
        if self.top().get_by_label("Server", exact=True).count():
            self.top().get_by_label("Server", exact=True).select_option(label="sfo-edge-01")
            for _ in range(10):
                self.top().get_by_role("button", name=re.compile("Show latest lines|Read again")).click()
                p.wait_for_timeout(1500)
                t = self.text()
                if "/hello.txt" in t:
                    break
                p.wait_for_timeout(2000)
        self.shot("access-log")
        rows = [flat(r.inner_text()) for r in self.top().locator(".eg-log tbody tr").all()[-3:]]
        check(f"{w}: Access log lists the servers and shows the edge's lines", "/hello.txt" in t and "eri_sig" not in t, f"servers: {states[:300]} || last lines: {rows}")
        p.keyboard.press("Escape")

        # Removing signed links asks first and names what becomes public.
        p.get_by_role("button", name=re.compile("Edit .* through a rollout")).click()
        p.wait_for_timeout(1500)
        m = p.locator("main")
        # A redirect that leads back into its own rule: the server's preview error shows on the field.
        sec(m, "Path rules")
        m.get_by_role("button", name="Add a rule").click()
        m.get_by_label("Path", exact=True).first.fill("/loop/")
        to = m.get_by_label("Send visitors to", exact=True).first
        to.fill("/loop/again/")
        m.get_by_role("button", name=re.compile("^Save")).first.click()
        p.wait_for_timeout(2500)
        self.shot("redirect-loop")
        msg = flat(to.locator("xpath=ancestor::div[contains(@class,'field')][1]").inner_text())
        check(f"{w}: a redirect loop is refused by the server and shown on 'Send visitors to'",
              to.get_attribute("aria-invalid") == "true" and re.search("leads back|never end|loop", msg.replace("/loop/again/", ""), re.I) is not None and not m.get_by_role("button", name="Start rollout").is_enabled(),
              f"aria-invalid {to.get_attribute('aria-invalid')}; {msg[:300]}")
        m.get_by_role("button", name="Remove rule-1", exact=True).click()
        sec(m, "Access")
        m.get_by_label("Serve only links signed with a key").uncheck()
        m.get_by_role("button", name=re.compile("^Save")).first.click()
        p.wait_for_timeout(2500)
        t = m.inner_text()
        self.shot("draft-unprotect")
        said = "Removes protection: Signed links" in t
        # A removal is not preselected as all at once: choose it, so the edge that is asked is in the first stage.
        m.get_by_label("Plan", exact=True).select_option("all")
        p.wait_for_timeout(1000)
        m.get_by_role("button", name="Start rollout").click()
        p.wait_for_timeout(800)
        self.shot("unprotect-confirm")
        dt = flat(self.text())
        asked = "This becomes public" in dt and "Signed links are no longer needed" in dt
        still = edge(dom, "/hello.txt")
        check(f"{w}: removing signed links is announced and asked for; nothing changed yet", said and asked and still[0] == 403, f"preview note {said}; edge {still}; dialog: {dt[:300]}")
        if asked:
            self.top().get_by_label("I understand what becomes public").check()
            self.top().get_by_role("button", name=re.compile("^Remove protection")).click()
            p.wait_for_timeout(4000)
            for _ in range(30):
                got = edge(dom, "/hello.txt")
                if got[0] == 200:
                    break
                time.sleep(1)
            self.shot("unprotected")
            check(f"{w}: after the confirmation the rollout removes the protection", got[0] == 200, f"{got} {flat(p.locator('main').inner_text())[-400:] if got[0] != 200 else ''}")
        check(f"{w}: no layout overflow in {self.n - first} screens of the protected service", not self.overflow, self.overflow[:8])

    def edge(self):
        """Edge feature screens (contract v47) on the fixture's proxy service "media" (-proxy):
        Check a request, and the four sections of the editor. Needs a controller that accepts
        the settings: every feature built, or web/mock in front of it. EDGE_WALK=1 adds this
        to the walk, EDGE_WALK=only runs nothing else."""
        w, p = self.w, self.p
        self.overflow, first = [], self.n
        self.go("/delivery")
        p.get_by_role("link", name=re.compile(r"^media\.route\.test")).first.click()
        p.wait_for_timeout(1200)
        p.get_by_role("button", name="Check a request").click()
        self.press("Check")
        p.wait_for_timeout(1000)
        self.shot("edge-check")
        t = self.text()
        check(f"{w}: Check a request shows the answer and what it does not cover", "A server would answer" in t and "It does not cover rate limits" in t, re.sub(r"\s+", " ", t)[-300:])
        p.keyboard.press("Escape")
        p.wait_for_timeout(300)
        p.get_by_role("button", name="Access log").click()
        p.wait_for_timeout(1500)
        before = self.text()
        self.press("Show latest lines")
        p.wait_for_timeout(1200)
        self.shot("edge-access-log")
        t = self.text()
        # Every read is audited: lines appear only when asked for, and the list has a refresh button.
        check(f"{w}: Access log shows each server's state and reads lines only on request", "Refresh the list" in t and "Latest " not in before.replace("Latest lines", "") and "newest last" in t,
              re.sub(r"\s+", " ", t)[:300])
        p.keyboard.press("Escape")
        p.get_by_role("button", name=re.compile("Edit .* through a rollout")).click()
        p.wait_for_timeout(1500)
        m = p.locator("main")
        closed = m.locator("details.eg-section:not([open])").count()
        lines = [s.inner_text().replace("\n", " ") for s in m.locator("details.eg-section > summary").all()]
        check(f"{w}: the four sections are closed and say what is on", closed == 4 and len(lines) == 4, lines)
        # Open each with the keyboard.
        for s in m.locator("details.eg-section > summary").all():
            s.focus()
            p.keyboard.press("Enter")
        check(f"{w}: Enter on a section's summary opens it", m.locator("details.eg-section[open]").count() == 4, m.locator("details.eg-section[open]").count())
        m.get_by_label("Compression", exact=True).select_option("gzip_br")
        m.get_by_label("Scripts of other websites may read this service", exact=True).select_option("any")
        m.get_by_label("Limit how many requests one visitor may make").check()
        if not m.get_by_label("Blocked address 1", exact=True).count():
            m.get_by_role("button", name="Block an address").click()
        m.get_by_label("Blocked address 1", exact=True).fill("203.0.113.0/24")
        if not m.get_by_label("Send visitors to", exact=True).count():
            m.get_by_role("button", name="Add a rule").click()
        m.get_by_label("Send visitors to", exact=True).first.fill("/new/")
        m.get_by_label("Write an access log on each server").check()
        self.shot("edge-sections")
        t = m.inner_text()
        fixed = ("it is not DDoS protection", "It is not access control", "all visitors share its address")
        check(f"{w}: rate limit, CORS and client address carry the required wording", all(x in t for x in fixed), [x for x in fixed if x not in t])
        m.get_by_role("button", name=re.compile("^Save")).first.click()
        p.wait_for_timeout(2000)
        self.shot("edge-draft-saved")
        t = m.inner_text()
        plan = m.get_by_label("Plan", exact=True).input_value() if m.get_by_label("Plan", exact=True).count() else ""
        check(f"{w}: a draft that adds protection says when it is complete and plans all at once", "complete only when the rollout is complete" in t and plan == "all", f"plan {plan}")
        check(f"{w}: no layout overflow in {self.n - first} edge screens", not self.overflow, self.overflow[:8])

    def publish_retry(self, name, domain):
        """Fix the refused domain in the open dialog, as an operator would."""
        d = self.top()
        if not d.get_by_label("Domains", exact=True).count():
            d.get_by_role("button", name=re.compile("Route & transport|Cancel|Back")).first.click()
            self.p.wait_for_timeout(400)
        self.fill("Domains", domain)
        self.press("Continue")
        self.press("Continue")
        self.press("Review and publish")
        self.press("Publish")
        self.p.wait_for_timeout(1500)


def main():
    os.makedirs(OUT, exist_ok=True)
    widths = [int(a) for a in sys.argv[1:]] or [1280, 375]
    with sync_playwright() as pw:
        b = pw.chromium.launch(channel="chrome", headless=True)
        for w in widths:
            page = b.new_context(viewport={"width": w, "height": 900 if w > 600 else 812}).new_page()
            page.set_default_timeout(8000)
            errs = []
            page.on("console", lambda m: errs.append(f"{m.type}: {m.text}") if m.type in ("error", "warning") else None)
            page.on("pageerror", lambda e: errs.append(f"exception: {e}"))
            bad = []
            page.on("response", lambda r: bad.append(f"{r.status} {r.request.method} {r.url.replace(BASE, '')} on {page.url.replace(BASE, '')}") if r.status >= 400 else None)
            page.goto(BASE + "/delivery")
            page.get_by_label("Email").fill("owner@route.test")
            page.get_by_label("Password").fill("route-fixture-password")
            page.get_by_role("button", name="Sign in").click()
            page.wait_for_timeout(1500)
            k = Walk(page, w)
            try:
                mode = os.environ.get("EDGE_WALK", "")
                if mode == "real":
                    k.protect()
                else:
                    if mode != "only":
                        k.run()
                    if mode:
                        k.edge()
            except Exception as e:
                page.screenshot(path=f"{OUT}/{w}-stopped.png", full_page=True)
                check(f"{w}: walk completed", False, f"after screen {k.n}: {str(e)[:400]}")
            # A refused publish answers 409 on purpose; Chrome logs it.
            # The strict refusal of the real walk (400) is on purpose too.
            real = [e for e in errs if not re.search(r"status of (400|401|409)" if os.environ.get("EDGE_WALK") == "real" else r"status of (401|409)", e)]
            check(f"{w}: no browser console errors", not real, f"{real[:3]}; refused requests: {sorted(set(bad))}")
        b.close()
    with open(".fixture/console.json", "w") as f:
        json.dump(results, f, indent=2)
    sys.exit(any(r["status"] == "FAIL" for r in results))


main()
