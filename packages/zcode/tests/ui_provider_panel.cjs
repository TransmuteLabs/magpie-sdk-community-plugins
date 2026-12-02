// Invoked by ui_e2e.py while its synthetic SDK accounts and loopback host are alive.
const assert = require("node:assert/strict");
const { chromium, webkit } = require("playwright");

async function inspect(engine, origin, provider, panel, accounts) {
  const browser = await engine.launch();
  try {
    const context = await browser.newContext({ serviceWorkers: "block" });
    await context.route("**/*", (route) => new URL(route.request().url()).origin === origin
      ? route.continue() : route.abort());
    const page = await context.newPage();
    page.setDefaultTimeout(10000);
    await page.goto(origin + "/?k=" + encodeURIComponent(process.env.MAGPIE_WEB_KEY));
    await page.goto(origin + "/?view=providers");
    await page.locator(`.row.provider[data-id="${provider}"] .who`).click();
    const selector = `#modal .plugin-slot[data-slot="provider"] [data-panel="${panel}"] iframe`;
    const iframe = page.locator(selector);
    await iframe.waitFor();
    assert.equal(await iframe.getAttribute("sandbox"), "allow-scripts");
    const frame = page.frameLocator(selector);
    const controls = frame.locator("main > section:first-child");
    const picker = controls.locator("#account");
    for (const [i, account] of accounts.entries()) {
      await picker.selectOption(account);
      // Wait for this account's native inventory response to reach the DOM.
      const inventory = controls.locator("#reset-five-hour").filter({ hasText: i === 0 ? /^1\./ : /^0$/ });
      await inventory.waitFor();
      assert.equal(await controls.locator("#reset-week").textContent(), "0");
      for (const [id, checked] of [
        ["policy-five-needed", i === 0], ["policy-five-expiry", false],
        ["policy-week-needed", false], ["policy-week-expiry", i === 0],
      ]) {
        const box = controls.locator(`input[type="checkbox"]#${id}`);
        await box.waitFor();
        assert.equal(await box.isEnabled(), true, id);
        assert.equal(await box.isChecked(), checked, id);
      }
    }
  } finally {
    await browser.close();
  }
}

async function main() {
  const [mode, origin, provider, panel, ...accounts] = process.argv.slice(2);
  for (const name of mode === "both" ? ["chromium", "webkit"] : [mode]) {
    await inspect({ chromium, webkit }[name], origin, provider, panel, accounts);
  }
}

main().catch((err) => { console.error(err); process.exitCode = 1; });
