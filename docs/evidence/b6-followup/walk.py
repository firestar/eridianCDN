# B6 follow-up browser check against tools/cloudfixture -mock-apis (OVH mock,
# subsidiary IE, EUR prices; 127.0.0.1 only, no cloud calls, no spend).
#
#   go run ./tools/cloudfixture -dir "$PWD/.fixture/b6fu" -listen 127.0.0.1:7400 -mock-apis
#   python3 -I docs/evidence/b6-followup/walk.py http://127.0.0.1:7400 desktop|mobile
#
# Checks: OVH form opens on an offered region (not BHS5); without a USD
# rate the flavor list is in native price order and eridian-node 1.4.0
# gets a size preselected; with the rate the Estimated cost panel does not
# overflow (no horizontal page scroll, aside content inside its box).
import json
import os
import re
import sys

from playwright.sync_api import expect, sync_playwright

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:7400"
MODE = sys.argv[2] if len(sys.argv) > 2 else "desktop"
OUT = os.path.dirname(os.path.abspath(__file__))
VIEW = {"desktop": (1280, 720), "mobile": (375, 812)}[MODE]
ACCOUNT = "OVH IE mock"
log = []


def shot(page, name, full=False):
    path = os.path.join(OUT, f"{MODE}-{name}.png")
    page.screenshot(path=path, full_page=full)
    log.append({"step": name, "file": os.path.basename(path)})


def check(cond, what):
    log.append({"check": what, "ok": bool(cond)})
    print(("ok   " if cond else "FAIL ") + what, flush=True)
    if not cond:
        raise AssertionError(what)


def overflow(page):
    return page.evaluate(
        """() => {
      const d = document.documentElement;
      const a = document.querySelector('.sv-estimate');
      const r = a ? a.getBoundingClientRect() : null;
      let worst = 0;
      if (a) for (const el of a.querySelectorAll('*')) {
        const b = el.getBoundingClientRect();
        if (b.width) worst = Math.max(worst, b.right - r.right);
      }
      return {page: d.scrollWidth - d.clientWidth, aside: a ? a.scrollWidth - a.clientWidth : -1, child: Math.round(worst)};
    }"""
    )


def open_ovh(page):
    page.goto(BASE + "/provisioning")
    page.get_by_role("button", name="Provision OVHcloud").click()
    expect(page.get_by_text(re.compile("Provision · OVHcloud"))).to_be_visible()
    expect(page.get_by_text("Loading this account's regions")).to_have_count(0)


def gra11(page):
    """Gravelines GRA11, the region of the original report."""
    region = page.get_by_role("combobox", name=re.compile("^Region"))
    region.click()
    region.fill("GRA11")
    page.wait_for_timeout(500)
    page.get_by_role("option", name=re.compile("GRA11|Gravelines")).first.click()
    page.wait_for_timeout(2000)

SIZE = re.compile("^(Flavor|Size|Server type|Instance type|Plan|Linode type)$")


def size_options(page):
    combo = page.get_by_role("combobox", name=SIZE)
    combo.click()
    page.wait_for_timeout(800)
    opts = page.get_by_role("option").all_inner_texts()
    page.keyboard.press("Escape")
    return opts


def pick_image(page, name):
    combo = page.get_by_role("combobox", name="Image", exact=True)
    if combo.input_value() == name:
        return
    combo.click()
    combo.fill(name)
    page.wait_for_timeout(800)
    page.get_by_role("option", name=re.compile("^" + re.escape(name))).first.click()

with sync_playwright() as p:
    br = p.chromium.launch(executable_path="/usr/bin/google-chrome", args=["--no-sandbox"])
    ctx = br.new_context(viewport={"width": VIEW[0], "height": VIEW[1]})
    page = ctx.new_page()
    page.set_default_timeout(30000)
    page.goto(BASE + "/accounts#cloud")
    page.get_by_label("Email").fill("owner@cloud.test")
    page.get_by_label("Password").fill("cloud-fixture-password")
    page.get_by_label("Password").press("Enter")
    expect(page.get_by_role("button", name="Use credentials from controller configuration")).to_be_visible()

    if page.get_by_text(ACCOUNT).count() == 0:
        page.get_by_role("button", name="Use credentials from controller configuration").click()
        page.get_by_label("Provider").select_option("ovh")
        page.get_by_label("Credential reference").select_option("ovh-mock")
        page.get_by_label("Display name").fill(ACCOUNT)
        page.get_by_role("button", name="Check and connect").click()
        expect(page.get_by_text(ACCOUNT).first).to_be_visible()

    # ---- item 3: default region is an offered one ----
    open_ovh(page)
    region = page.get_by_role("combobox", name=re.compile("^Region"))
    expect(region).to_be_visible()
    page.wait_for_timeout(2000)
    val = region.input_value()
    check("Beauharnois" not in val and "BHS5" not in val, f"OVH form opens on an offered region: {val!r}")
    region.click()
    page.wait_for_timeout(500)
    bhs = page.get_by_role("option", name=re.compile("Beauharnois|BHS5"))
    check(bhs.count() == 1 and bhs.get_attribute("aria-disabled") == "true", "BHS5 listed unavailable with its reason")
    shot(page, "01-region-list")
    page.keyboard.press("Escape")
    gra11(page)

    rate_missing = page.get_by_role("alert").filter(has_text="No USD rate for EUR").count() > 0
    if rate_missing:
        # ---- item 4: own image gets a size without the USD rate ----
        pick_image(page, "eridian-node 1.4.0")
        page.wait_for_timeout(2500)
        check(page.get_by_text("No size runs this image here.").count() == 0, "eridian-node 1.4.0: no 'No size runs this image here.' without a rate")
        sz = page.get_by_role("combobox", name=SIZE)
        check(sz.input_value().startswith("d2-2"), f"cheapest flavor preselected without a rate: {sz.input_value()!r}")
        shot(page, "02-own-image-no-rate", full=True)
        # ---- item 2: native price order without a rate ----
        opts = size_options(page)
        prices = []
        for o in opts:
            m = re.search(r"€([0-9.,]+)/mo", o)
            if m:
                prices.append(float(m.group(1).replace(",", "")))
        log.append({"flavors": opts})
        check(len(prices) >= 3 and prices == sorted(prices), f"flavors in native price order without a rate: {prices}")
        sz.click()
        page.wait_for_timeout(500)
        shot(page, "03-flavors-no-rate")
        page.keyboard.press("Escape")
        # Set the rate through the alert's link.
        page.get_by_role("alert").filter(has_text="No USD rate for EUR").get_by_role("link").click()
        page.get_by_label("USD per 1 EUR").fill("1.08")
        page.get_by_role("button", name="Review changes").click()
        page.get_by_role("button", name="Save rates").click()
        expect(page.get_by_text(re.compile("USD rates saved"))).to_be_visible()
        open_ovh(page)
        gra11(page)
        pick_image(page, "eridian-node 1.4.0")

    # ---- item 1: estimate panel fits ----
    expect(page.locator(".est-usd")).to_contain_text("1 EUR = 1.08 USD", timeout=30000)
    aside = page.get_by_role("complementary", name="Estimated cost")
    expect(aside).to_contain_text("included with the size")
    o = overflow(page)
    log.append({"overflow": o})
    check(o["page"] <= 0, f"no horizontal page scroll: {o}")
    check(o["aside"] <= 0 and o["child"] <= 1, f"estimate content stays inside the panel: {o}")
    aside.scroll_into_view_if_needed()
    shot(page, "04-estimate")
    shot(page, "05-estimate-full", full=True)
    br.close()

with open(os.path.join(OUT, f"{MODE}-run.json"), "w") as f:
    json.dump(log, f, indent=1)
print("ok", MODE, len(log))
