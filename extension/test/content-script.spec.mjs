import { expect, test } from "@playwright/test";
import { readFile } from "node:fs/promises";

const assets = new Map([
  ["/", new URL("./harness.html", import.meta.url)],
  ["/src/directive.js", new URL("../src/directive.js", import.meta.url)],
  ["/src/caveman.js", new URL("../src/caveman.js", import.meta.url)],
]);

test.beforeEach(async ({ page }) => {
  await page.route("https://chatgpt.com/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    const file = assets.get(path);
    if (!file) return route.fulfill({ status: 404, body: "not found" });
    await route.fulfill({
      status: 200,
      contentType: path.endsWith(".js") ? "text/javascript" : "text/html",
      body: await readFile(file),
    });
  });
  await page.goto("https://chatgpt.com/");
  await expect(page.locator("#caveman-indicator")).toBeVisible();
});

test("first Enter sends full primer and later click sends short reminder exactly once", async ({ page }) => {
  await page.evaluate(() => {
    window.cavemanTest.type("first prompt");
    window.cavemanTest.pressEnter();
  });
  await expect.poll(() => page.evaluate(() => window.cavemanTest.transcript())).toHaveLength(1);
  let transcript = await page.evaluate(() => window.cavemanTest.transcript());
  expect(transcript[0]).toContain("[Caveman mode is ON");
  expect(transcript[0]).toContain("Mode CAVEMAN");
  expect(transcript[0]).toMatch(/\n\nfirst prompt$/);

  await page.waitForTimeout(250);
  await page.evaluate(() => {
    window.cavemanTest.type("second prompt");
    window.cavemanTest.clickSend();
  });
  await expect.poll(() => page.evaluate(() => window.cavemanTest.transcript())).toHaveLength(2);
  transcript = await page.evaluate(() => window.cavemanTest.transcript());
  expect(transcript[1]).toMatch(/^\[stay in caveman mode — CAVEMAN\]\n{2,}second prompt$/);
  expect(transcript[1].match(/\[stay in caveman mode/g)).toHaveLength(1);
});

test("site disable and indicator toggle preserve raw outgoing prompt", async ({ page }) => {
  await page.evaluate(async () => {
    await window.cavemanTest.setStorage({ sites: { "chatgpt.com": false } });
    window.cavemanTest.type("site disabled");
    window.cavemanTest.clickSend();
  });
  await expect.poll(() => page.evaluate(() => window.cavemanTest.transcript())).toEqual(["site disabled"]);

  await page.evaluate(() => window.cavemanTest.setStorage({ sites: {}, enabled: true, level: "ultracave" }));
  await expect(page.locator("#caveman-indicator")).toContainText("ultracave");
  await page.locator("#caveman-indicator").click();
  await expect(page.locator("#caveman-indicator")).toBeHidden();
  await page.evaluate(() => {
    window.cavemanTest.type("master disabled");
    window.cavemanTest.clickSend();
  });
  await expect.poll(() => page.evaluate(() => window.cavemanTest.transcript())).toEqual([
    "site disabled",
    "master disabled",
  ]);
});

test("modifier Enter, blank draft, and already-prefixed prompt never get duplicate injection", async ({ page }) => {
  await page.evaluate(() => {
    window.cavemanTest.type("shift newline");
    window.cavemanTest.pressEnter({ shiftKey: true });
  });
  await page.waitForTimeout(80);
  expect(await page.evaluate(() => window.cavemanTest.transcript())).toEqual([]);

  await page.evaluate(() => {
    window.cavemanTest.type("   ");
    window.cavemanTest.clickSend();
  });
  await page.waitForTimeout(80);
  expect(await page.evaluate(() => window.cavemanTest.transcript())).toEqual([]);

  await page.evaluate(() => {
    window.cavemanTest.type("[stay in caveman mode — CAVEMAN]\n\nalready prefixed");
    window.cavemanTest.clickSend();
  });
  await expect.poll(() => page.evaluate(() => window.cavemanTest.transcript())).toEqual([
    "[stay in caveman mode — CAVEMAN]\n\nalready prefixed",
  ]);
});

// Sends one prompt through the send button and returns what the mock app received.
async function send(page, text) {
  const before = (await page.evaluate(() => window.cavemanTest.transcript())).length;
  await page.evaluate((t) => {
    window.cavemanTest.type(t);
    window.cavemanTest.clickSend();
  }, text);
  await expect.poll(() => page.evaluate(() => window.cavemanTest.transcript())).toHaveLength(before + 1);
  return (await page.evaluate(() => window.cavemanTest.transcript())).at(-1);
}
const settings = (page, value) => page.evaluate((v) => window.cavemanTest.setStorage(v), value);
const primerFor = (mode, prompt) => new RegExp(`^\\[Caveman mode is ON[^\\n]*Mode ${mode}:[^\\n]*\\]\\n{2,}${prompt}$`);
const reminderFor = (mode, prompt) => new RegExp(`^\\[stay in caveman mode — ${mode}\\]\\n{2,}${prompt}$`);

test("enabling mid-chat sends the full primer before any reminder", async ({ page }) => {
  await settings(page, { enabled: false });
  expect(await send(page, "raw one")).toBe("raw one");
  await settings(page, { enabled: true });
  expect(await send(page, "two")).toMatch(primerFor("CAVEMAN", "two"));
  expect(await send(page, "three")).toMatch(reminderFor("CAVEMAN", "three"));
});

test("a mode change sends that mode's rules, and switching back sends the earlier rules again", async ({ page }) => {
  expect(await send(page, "one")).toMatch(primerFor("CAVEMAN", "one"));
  await settings(page, { level: "megacave" });
  expect(await send(page, "two")).toMatch(primerFor("MEGACAVE", "two"));
  expect(await send(page, "three")).toMatch(reminderFor("MEGACAVE", "three"));
  await settings(page, { level: "megacave" }); // re-selecting the same mode changes nothing
  expect(await send(page, "four")).toMatch(reminderFor("MEGACAVE", "four"));
  await settings(page, { level: "caveman" });
  expect(await send(page, "five")).toMatch(primerFor("CAVEMAN", "five"));
});

test("stop caveman then re-enable sends the full primer again", async ({ page }) => {
  expect(await send(page, "one")).toMatch(primerFor("CAVEMAN", "one"));
  expect(await send(page, "stop caveman")).toBe("stop caveman");
  await expect(page.locator("#caveman-indicator")).toBeHidden();
  await settings(page, { enabled: true });
  expect(await send(page, "two")).toMatch(primerFor("CAVEMAN", "two"));
  expect(await send(page, "three")).toMatch(reminderFor("CAVEMAN", "three"));
});

test("reloading a chat keeps the reminder, and a mode switch after reload sends the new rules", async ({ page }) => {
  await settings(page, { level: "ultracave" });
  expect(await send(page, "one")).toMatch(primerFor("ULTRACAVE", "one"));
  await page.reload();
  await expect(page.locator("#caveman-indicator")).toContainText("ultracave");
  expect(await send(page, "two")).toMatch(reminderFor("ULTRACAVE", "two"));
  await settings(page, { level: "caveman" });
  expect(await send(page, "three")).toMatch(primerFor("CAVEMAN", "three"));
});

test("a primer quoted by the user or in a model reply does not count as sent rules", async ({ page }) => {
  const primer = await page.evaluate(() => window.CavemanDirective.buildPrimer("caveman"));
  await settings(page, { enabled: false });
  await send(page, `quote: ${primer}`);
  await page.evaluate((text) => window.cavemanTest.reply(text), primer);
  await settings(page, { enabled: true });
  expect(await send(page, "one")).toMatch(primerFor("CAVEMAN", "one"));
});
