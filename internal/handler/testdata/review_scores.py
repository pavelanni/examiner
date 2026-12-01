"""Browser interactions for TestBrowserReviewScores (Python Playwright and Chromium)."""

from contextlib import nullcontext
import os
import sys
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright


def open_review(browser, url, *, javascript):
    origin = urlsplit(url)
    context = browser.new_context(java_script_enabled=javascript)
    external = []

    def localhost_only(route):
        if urlsplit(route.request.url).netloc == origin.netloc:
            route.continue_()
        else:
            external.append(route.request.url)
            route.abort()

    context.route("**/*", localhost_only)
    page = context.new_page()
    page.goto(f"{origin.scheme}://{origin.netloc}/login")
    page.locator("#username").fill("reviewer")
    page.locator("#password").fill("test-reviewer")
    page.locator("form button").click()
    page.goto(url)
    return context, page, external


def save_score(page, comment, status):
    form = page.locator('form:has([name="teacher_score"])')
    # Examiner keeps the override form inside a closed details element.
    closed = page.locator("details:not([open])").filter(has=form)
    if closed.count():
        closed.locator("summary").click()
    expect(form.locator("[name=teacher_score]")).to_have_value("7.3")
    form.locator("[name=teacher_comment]").fill(comment)
    navigation = page.expect_navigation(wait_until="load") if status == 303 else nullcontext()
    with navigation, page.expect_response(lambda r: r.request.method == "POST" and "/score/" in r.url) as sent:
        form.locator("button").click()
    assert sent.value.status == status
    assert not urlsplit(page.url).query
    expect(form.locator("[name=teacher_comment]")).to_have_value(comment)


def finalize(page):
    form = page.locator('form[action$="/finalize"]')
    expect(form.locator("[name=final_grade]")).to_have_value("42.9")
    with page.expect_navigation(wait_until="load"), page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/finalize")) as sent:
        form.locator("button").click()
    assert sent.value.status == 303


if __name__ == "__main__":
    examiner, grader = sys.argv[1:]
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=os.getenv("CHROMIUM_PATH"))
        context, page, _ = open_review(browser, examiner, javascript=False)
        save_score(page, "Examiner decimal", 303)
        finalize(page)
        context.close()

        context, page, external = open_review(browser, grader, javascript=True)
        expect(page.locator("[name=final_grade]")).to_have_value("42.9")
        save_score(page, "Offline with HTMX", 200)
        expect(page.get_by_text("Score saved", exact=True)).to_be_visible()
        expect(page.locator("#final-grade-input")).to_have_value("42.9")
        assert page.locator("#final-grade-input").evaluate("input => input.checkValidity()")
        assert page.locator("html").evaluate("el => getComputedStyle(el).getPropertyValue('--pico-font-family').trim()")
        assert not external, external
        context.close()

        context, page, external = open_review(browser, grader, javascript=False)
        expect(page.locator('form:has([name=teacher_score]) textarea')).to_have_value("Offline with HTMX")
        save_score(page, "Offline without JavaScript", 303)
        page.reload()
        expect(page.locator('form:has([name=teacher_score]) textarea')).to_have_value("Offline without JavaScript")
        finalize(page)
        page.goto(grader)
        with page.expect_download() as download:
            page.get_by_role("link", name="Download Report (Markdown)").click()
        report = download.value.path().read_text()
        assert "42.9%" in report and "Offline without JavaScript" in report
        assert not external, external
        context.close()
        browser.close()
