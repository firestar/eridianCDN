# Card B6 browser walkthrough against tools/cloudfixture -budget hetzner,ovh
# (127.0.0.1 only, fake providers, no cloud calls, no spend). Saves
# screenshots next to this file, desktop (1280x900) and mobile (375x812).
#
#   go run ./tools/cloudfixture -dir .fixture/b6 -listen 127.0.0.1:7496 -budget hetzner,ovh
#   python3 -I docs/evidence/b6-console/walkthrough.py http://127.0.0.1:7496 desktop|mobile
#
# Steps: add a Hetzner Cloud account by keyboard (malformed token, then a
# token the provider rejects, then a good one), open the OVHcloud form,
# provision with no EUR rate (blocked), set the rate on Settings > Currency
# rates, pick a size with an included disk, review the EUR estimate,
# create, remove the server and delete the account. AWS stays in USD.
import json
import os
import re
import sys

from playwright.sync_api import expect, sync_playwright

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:7496"
MODE = sys.argv[2] if len(sys.argv) > 2 else "desktop"
OUT = os.path.dirname(os.path.abspath(__file__))
VIEW = {"desktop": (1280, 900), "mobile": (375, 812)}[MODE]
NAME = "Hetzner EU" if MODE == "desktop" else "Hetzner EU mobile"
log = []


def shot(page, name, full=False):
    path = os.path.join(OUT, f"{MODE}-{name}.png")
    page.screenshot(path=path, full_page=full)
    log.append({"step": name, "file": os.path.basename(path), "url": page.url})


def check(cond, what):
    log.append({"check": what, "ok": bool(cond)})
    if not cond:
        raise AssertionError(what)


with sync_playwright() as p:
    br = p.chromium.launch(executable_path="/usr/bin/google-chrome", args=["--no-sandbox"])
    ctx = br.new_context(viewport={"width": VIEW[0], "height": VIEW[1]})
    page = ctx.new_page()
    page.set_default_timeout(20000)
    page.goto(BASE + "/accounts#cloud")
    page.get_by_label("Email").fill("owner@cloud.test")
    page.get_by_label("Password").fill("cloud-fixture-password")
    page.get_by_label("Password").press("Enter")

    # ---- add account (keyboard on the provider picker) ----
    page.get_by_role("button", name="Add cloud account").click()
    expect(page.get_by_role("heading", name="Which provider?")).to_be_visible()
    radios = page.get_by_role("radio")
    names = [radios.nth(i).get_attribute("value") for i in range(radios.count())]
    check(names == ["aws", "azure", "gcp", "hetzner", "ovh"], f"picker offers exactly the controller's providers in order: {names}")
    shot(page, "01-provider-picker")
    page.get_by_role("radio", name=re.compile("^AWS")).focus()
    for _ in range(3):
        page.keyboard.press("ArrowDown")
    check(page.get_by_role("radio", name=re.compile("^Hetzner Cloud")).is_checked(), "arrow keys select Hetzner Cloud")
    page.keyboard.press("Enter")
    expect(page.get_by_role("heading", name="Prepare Hetzner Cloud access")).to_be_visible()
    shot(page, "02-guide")
    page.get_by_role("button", name="Continue").click()
    tok = page.get_by_label("API token")
    check(tok.get_attribute("type") == "password", "token input is a password field")
    tok.fill("tooshort")
    page.get_by_role("button", name="Continue").click()
    expect(page.get_by_text("A Hetzner Cloud API token is 64 letters and digits")).to_be_visible()
    check(tok.get_attribute("aria-invalid") == "true", "shape error is on the token input")
    shot(page, "03-token-shape-error")
    tok.fill("wrongTOKEN0123456789abcdefghijABCDEFGHIJ0123456789abcdefghijABCD")
    page.get_by_role("button", name="Continue").click()
    page.get_by_label("Display name").fill(NAME)
    page.get_by_role("button", name="Test connection").click()
    expect(page.get_by_text("Connection failed")).to_be_visible()
    shot(page, "04-wrong-token")
    page.get_by_role("button", name="Back").click()
    page.get_by_label("API token").fill("goodTOKEN0123456789abcdefghijABCDEFGHIJ0123456789abcdefghijABCDE")
    page.get_by_role("button", name="Continue").click()
    page.get_by_role("button", name="Test connection").click()
    expect(page.get_by_text("Connection works")).to_be_visible()
    page.get_by_label("Your current password").fill("cloud-fixture-password")
    page.get_by_role("button", name="Save", exact=True).click()
    expect(page.get_by_text(f"{NAME} connected. Its credentials are stored")).to_be_visible()
    shot(page, "05-account-saved")

    # ---- OVHcloud form: OpenStack user, password, project ID, subsidiary list ----
    page.get_by_role("button", name="Add cloud account").click()
    page.get_by_role("radio", name=re.compile("^OVHcloud")).check()
    page.get_by_role("button", name="Continue").click()
    page.get_by_role("button", name="Continue").click()
    page.get_by_label("OpenStack user name").fill("admin")
    page.get_by_label("OpenStack password").fill("short")
    page.get_by_label("Project ID").fill("xyz")
    sub = page.get_by_role("combobox", name="OVHcloud subsidiary")
    sub.click()
    sub.fill("United")
    page.get_by_role("option", name=re.compile("United States")).click()
    page.get_by_role("button", name="Continue").click()
    for f in ["OpenStack user name", "OpenStack password", "Project ID"]:
        check(page.get_by_label(f).get_attribute("aria-invalid") == "true", f"OVH error lands on {f}")
    shot(page, "06-ovh-form-errors", full=True)
    page.get_by_role("button", name="Cancel").first.click()

    # ---- provision with no EUR rate: blocked, link to the setting ----
    page.goto(BASE + "/provisioning")
    page.get_by_role("button", name="Provision Hetzner Cloud").click()
    alert = page.get_by_role("alert").filter(has_text="No USD rate for EUR")
    expect(alert).to_be_visible()
    page.wait_for_timeout(1500)
    check(page.get_by_role("button", name="Review provisioning").is_disabled(), "review is blocked without a rate")
    shot(page, "07-missing-rate", full=True)
    alert.get_by_role("link").click()
    page.wait_for_url(re.compile("/settings/currency"))
    expect(page.get_by_role("heading", name="USD rates of billing currencies")).to_be_visible()
    rate = page.get_by_label("USD per 1 EUR")
    rate.fill("abc")
    check(page.get_by_role("button", name="Review changes").is_disabled(), "bad rate cannot be reviewed")
    expect(page.get_by_text("EUR: enter the USD value of 1 EUR")).to_be_visible()
    shot(page, "08-rate-error")
    rate.fill("1.08")
    page.get_by_role("button", name="Review changes").click()
    shot(page, "09-rate-review")
    page.get_by_role("button", name="Save rates").click()
    expect(page.get_by_text("USD rates saved: EUR 1.08.")).to_be_visible()
    shot(page, "10-rates-saved", full=True)

    # ---- size with an included disk, EUR estimate, create ----
    page.goto(BASE + "/provisioning")
    page.get_by_role("button", name="Provision Hetzner Cloud").click()
    # Cheapest size with enough memory is preselected: it lists no traffic.
    expect(page.get_by_text("Comes with cx-unknown: 20 GiB")).to_be_visible(timeout=30000)
    aside = page.get_by_role("complementary", name="Estimated cost")
    expect(aside).to_contain_text("unknown (the provider lists none for this size)")
    shot(page, "11-traffic-unknown", full=True)
    size = page.get_by_role("combobox", name="Server type")
    size.click()
    page.wait_for_timeout(500)
    shot(page, "12-size-list")
    page.get_by_role("option", name=re.compile("^cx22")).click()
    expect(page.get_by_text("Comes with cx22: 40 GiB")).to_be_visible()
    disk = page.get_by_label("Disk (GiB)")
    check(disk.get_attribute("readonly") is not None, "disk input is read-only when the size includes the disk")
    expect(page.locator(".est-total")).to_contain_text("€4.59")
    expect(page.locator(".est-usd")).to_contain_text("1 EUR = 1.08 USD")
    expect(aside).to_contain_text("20 TiB per server")
    shot(page, "13-eur-estimate", full=True)
    page.get_by_label("Name prefix").fill("hz" + ("m" if MODE == "mobile" else "d"))
    page.wait_for_timeout(1000)
    page.get_by_role("button", name="Review provisioning").click()
    dlg = page.get_by_role("dialog")
    expect(dlg).to_contain_text("40 GiB disk included with the size")
    expect(dlg).to_contain_text("1 EUR = 1.08 USD")
    shot(page, "14-review")
    dlg.get_by_role("button", name=re.compile("^Provision 1 for €")).click()
    expect(page.get_by_text(re.compile("Provision of 1 server queued"))).to_be_visible()
    shot(page, "15-created")

    # ---- delete: cancel the provision (cleanup deletes the instance), then delete the account ----
    # (The fixture's budget fake installs the server but its enroll does not
    # finish; see README. Cancel exercises the delete path end to end.)
    page.wait_for_timeout(6000)
    shot(page, "16-job-running", full=True)
    page.get_by_role("button", name="Cancel provision 1 × cx22 in fsn1").click()
    page.get_by_role("button", name="Cancel provisioning").click()
    expect(page.get_by_text("Cleanup finished").first).to_be_visible(timeout=30000)
    job = page.get_by_role("listitem", name="1 × cx22 · Hetzner Cloud · fsn1")
    expect(job).to_contain_text("Deleted")
    expect(job).to_contain_text("€4.59/mo (≈ $4.96)")
    shot(page, "17-server-deleted", full=True)
    page.goto(BASE + "/accounts#cloud")
    page.get_by_role("button", name=f"Delete account {NAME}").click()
    page.get_by_role("button", name="Confirm delete").click()
    expect(page.get_by_role("button", name=f"Delete account {NAME}")).to_have_count(0, timeout=15000)
    log.append({"check": "account deleted", "ok": True})
    shot(page, "18-account-deleted")

    # ---- AWS unchanged: USD, priced disk ----
    page.goto(BASE + "/provisioning")
    page.get_by_role("button", name="Provision AWS").click()
    expect(page.locator(".est-total")).to_contain_text("$", timeout=30000)
    check(page.locator(".est-usd").count() == 0, "AWS estimate has no currency line")
    check(page.get_by_label(re.compile("disk \\(GiB\\)")).get_attribute("readonly") is None, "AWS disk stays editable")
    shot(page, "19-aws-unchanged", full=True)
    br.close()

with open(os.path.join(OUT, f"{MODE}-run.json"), "w") as f:
    json.dump(log, f, indent=1)
print("ok", MODE, len(log))
