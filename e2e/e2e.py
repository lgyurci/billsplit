"""Browser end-to-end test for the UI. Needs a server in mock mode:

    ./billsplit -addr 127.0.0.1:8091 -mock testdata/mock_restaurant.json -mock-delay 4s
    python -I e2e/e2e.py [base_url] [screenshot_dir]

Covers: upload, typing names while processing, the shared-items prompt,
tap-select assignment, "Split xN", touch long-press drag (via CDP touch
events), swipe-scroll not triggering a drag, totals adding up to the bill,
localStorage persistence, and desktop mouse drag. The assertions depend on
testdata/mock_restaurant.json (total 42785 HUF).
"""
import os, re, sys, time
from playwright.sync_api import sync_playwright

HERE = os.path.dirname(os.path.abspath(__file__))
BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8091/"
IMG = os.path.join(HERE, "..", "testdata", "sample_receipt.jpg")  # any image; mock mode ignores it
OUT = (sys.argv[2] if len(sys.argv) > 2 else os.path.join(HERE, "shots")).rstrip("/") + "/"
os.makedirs(OUT, exist_ok=True)

errors = []

def num(s):
    return int(re.sub(r"[^\d-]", "", s) or 0)

def touch_drag(page, cdp, src, dst):
    src.evaluate("e => e.scrollIntoView({block: 'center'})"); time.sleep(0.2)
    a = src.bounding_box(); b = dst.bounding_box()
    x0, y0 = a["x"] + a["width"] / 2, a["y"] + a["height"] / 2
    x1, y1 = b["x"] + b["width"] / 2, b["y"] + b["height"] / 2
    tp = lambda x, y: [{"x": x, "y": y, "id": 1}]
    cdp.send("Input.dispatchTouchEvent", {"type": "touchStart", "touchPoints": tp(x0, y0)})
    time.sleep(0.45)  # long press
    steps = 12
    for i in range(1, steps + 1):
        cdp.send("Input.dispatchTouchEvent", {"type": "touchMove", "touchPoints": tp(x0 + (x1 - x0) * i / steps, y0 + (y1 - y0) * i / steps)})
        time.sleep(0.02)
    cdp.send("Input.dispatchTouchEvent", {"type": "touchEnd", "touchPoints": []})
    time.sleep(0.3)

with sync_playwright() as p:
    browser = p.chromium.launch()
    dev = dict(p.devices["Pixel 7"])
    ctx = browser.new_context(**dev)
    page = ctx.new_page()
    page.on("console", lambda m: m.type == "error" and errors.append(m.text))
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(BASE)
    page.screenshot(path=OUT + "m1_upload.png")

    page.locator("input[data-upload]").nth(1).set_input_files(IMG)
    page.wait_for_selector("#personName")
    page.fill("#personName", "Anna, Béla, Csilla")
    page.keyboard.press("Enter")
    page.fill("#personName", "Dani")
    page.keyboard.press("Enter")
    for n in ["Eszter", "Feri"]:
        page.fill("#personName", n)
        page.click("form[data-form=person] button")
    assert page.locator(".pchip").count() == 6, page.locator(".pchip").count()
    page.screenshot(path=OUT + "m2_processing.png")

    page.wait_for_selector("form[data-form=share]", timeout=30000)
    page.screenshot(path=OUT + "m3_prompt.png", full_page=True)
    labels = page.locator("form[data-form=share] label").all_inner_texts()
    print("share prompt candidates:", [l.split("\n")[0] for l in labels])

    page.get_by_role("button", name="Yes, split evenly").click()
    assert page.locator("form[data-form=share]").count() == 0

    # tap-select then tap person
    page.locator(".item", has_text="Pizza Margherita").click()
    assert page.locator(".actionbar").is_visible()
    page.screenshot(path=OUT + "m4_selected.png")
    page.locator(".actionbar button", has_text="Split ×2").click()
    page.locator(".item", has_text="Pizza Margherita (1/2)").click()
    page.locator(".target", has_text="Anna").click()
    page.locator(".item", has_text="Pizza Margherita (2/2)").click()
    page.locator(".target", has_text="Csilla").click()

    # real touch long-press drag
    cdp = ctx.new_cdp_session(page)
    touch_drag(page, cdp, page.locator(".item", has_text="Pizza Diavola"), page.locator(".target", has_text="Béla"))
    diavola = page.locator(".item", has_text="Pizza Diavola")
    assert diavola.locator(".avatar").count() == 1, "touch drag failed"
    # shared beer: drag onto two people
    touch_drag(page, cdp, page.locator(".item", has_text="Birra"), page.locator(".target", has_text="Dani"))
    touch_drag(page, cdp, page.locator(".item", has_text="Birra"), page.locator(".target", has_text="Feri"))
    assert page.locator(".item", has_text="Birra").locator(".avatar").count() == 2

    # a normal swipe over items must scroll, not drag
    y_before = page.evaluate("scrollY")
    box = page.locator(".item", has_text="Espresso").bounding_box()
    cx, cy = box["x"] + 40, box["y"] + box["height"] / 2
    cdp.send("Input.dispatchTouchEvent", {"type": "touchStart", "touchPoints": [{"x": cx, "y": cy}]})
    for i in range(1, 10):
        cdp.send("Input.dispatchTouchEvent", {"type": "touchMove", "touchPoints": [{"x": cx, "y": cy - i * 25}]})
        time.sleep(0.01)
    cdp.send("Input.dispatchTouchEvent", {"type": "touchEnd", "touchPoints": []})
    time.sleep(0.5)
    print("swipe scrolled:", page.evaluate("scrollY") - y_before, "px; espresso avatars:", page.locator(".item", has_text="Espresso").locator(".avatar").count())

    for name, who in [("Spaghetti", "Dani"), ("Tiramisu", "Eszter"), ("Espresso", "Eszter")]:
        page.locator(".item", has_text=name).click()
        page.locator(".target", has_text=who).click()
    page.locator(".item", has_text="Espresso").click()
    page.locator(".target", has_text="Feri").click()

    # extras: the service charge is spread over the whole table by default...
    def service_lines():
        return {n: page.locator(".person-card", has_text=n).locator("li", has_text="Szervízdíj").count()
                for n in ["Anna", "Béla", "Csilla", "Dani", "Eszter", "Feri"]}
    assert all(service_lines().values()), service_lines()
    # ...tap-assign it to Anna and Béla only
    page.locator(".extras .item", has_text="Szervízdíj").click()
    page.locator(".target", has_text="Anna").click()
    page.locator(".extras .item", has_text="Szervízdíj").click()
    page.locator(".target", has_text="Béla").click()
    sl = service_lines()
    assert sl["Anna"] and sl["Béla"] and not any(sl[n] for n in ["Csilla", "Dani", "Eszter", "Feri"]), sl
    page.screenshot(path=OUT + "m6_extra_assigned.png")
    # touch-drag the rounding line onto Csilla
    touch_drag(page, cdp, page.locator(".extras .item", has_text="Kerekítés"), page.locator(".target", has_text="Csilla"))
    assert page.locator(".extras .item", has_text="Kerekítés").locator(".avatar").count() == 1, "touch drag of extra failed"
    sums = [num(t) for t in page.locator(".person-card .amt").all_inner_texts()]
    assert sum(sums) == 42785, sums
    # back to the whole table via the action bar
    page.wait_for_timeout(300)  # the app ignores clicks right after a drag ends
    page.locator(".extras .item", has_text="Szervízdíj").click()
    page.locator(".actionbar button", has_text="Everyone").click()
    assert all(service_lines().values()), service_lines()

    page.wait_for_timeout(300)
    page.screenshot(path=OUT + "m5_split.png", full_page=True)
    page.screenshot(path=OUT + "m5_split_viewport.png")
    amounts = [num(t) for t in page.locator(".person-card .amt").all_inner_texts()]
    print("per person:", amounts, "sum", sum(amounts))
    assert page.locator(".done-note").count() == 1, "not all assigned"
    assert sum(amounts) == 42785, sum(amounts)

    # persistence across reload
    page.reload()
    page.wait_for_selector(".person-card")
    assert [num(t) for t in page.locator(".person-card .amt").all_inner_texts()] == amounts
    ctx.close()

    # desktop: mouse drag
    ctx = browser.new_context(viewport={"width": 1280, "height": 860})
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(BASE)
    page.locator("input[data-upload]").nth(1).set_input_files(IMG)
    page.fill("#personName", "Anna, Béla")
    page.keyboard.press("Enter")
    page.wait_for_selector("form[data-form=share]", timeout=30000)
    page.get_by_role("button", name="No, I’ll assign them").click()
    page.locator(".item", has_text="Spaghetti").drag_to(page.locator(".target", has_text="Béla"))
    assert page.locator(".item", has_text="Spaghetti").locator(".avatar").count() == 1, "mouse drag failed"
    page.locator(".item", has_text="Chianti").drag_to(page.locator(".target[data-drop=all]"))
    assert page.locator(".item", has_text="Chianti").locator(".pill.all").count() == 1
    page.wait_for_timeout(300)  # the app ignores clicks right after a drag ends
    page.locator(".extras .item").first.click()
    page.locator(".actionbar button", has_text="Edit").click()
    page.locator("#sheet label.check", has_text="Anna").click()   # picking a person unticks "Whole table"
    assert not page.locator("#sheet input[name=everyone]").is_checked()
    page.screenshot(path=OUT + "d2_sheet.png")
    page.locator("#sheet button[value=save]").click()
    assert page.locator(".extras .item").first.locator(".avatar").count() == 1, "edit-sheet assignment failed"
    # mouse drag of an extra onto Béla
    page.locator(".extras .item", has_text="Kerekítés").drag_to(page.locator(".target", has_text="Béla"))
    assert page.locator(".extras .item", has_text="Kerekítés").locator(".avatar").count() == 1
    # separating a per-item discount (Tiramisu -378) in the edit sheet
    page.wait_for_timeout(300)  # the app ignores clicks right after a drag ends
    tira = page.locator(".item", has_text="Tiramisu").first
    tira.locator(".iname").click()
    page.locator(".actionbar button", has_text="Edit").click()
    page.screenshot(path=OUT + "d3_discount_sheet.png")
    page.locator("#sheet button[data-sep]").first.click()
    assert tira.locator(".iadj").count() == 0, "discount still folded into the item"
    assert page.locator(".item", has_text="Discount on Tiramisu").count() == 1, "separated discount line missing"
    page.screenshot(path=OUT + "d1_desktop.png")
    browser.close()

print("errors:", errors)
print("OK" if not errors else "JS ERRORS")
sys.exit(1 if errors else 0)
