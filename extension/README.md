# Caveman Mode (browser extension)

Toggle **caveman mode** on ChatGPT, Claude, and Gemini. When it's on, the
extension adds a short caveman instruction to each message you send, so the AI
aims to reply in a compact, high-density style while preserving technical substance.

It only ever adds text to **your outgoing message**. The full primer (the caveman
skill, compacted) goes out whenever the chat does not have the selected mode's
rules yet: on the first message, and on the next one after you turn it on
mid-chat, switch mode, or turn it back on after `stop caveman`. Every other
message gets a tiny "stay caveman" reminder. To tell which, it checks your own
earlier messages in the open chat, never the AI's replies; if it can't read them,
it sends the full primer again. The injected directive is plainly visible in the
chat. No network requests, no analytics — everything runs locally in your browser.

The primer also tells the model to use TOON fences for large tabular structured
output when compactness matters and you did not request a specific
format/protocol, while explicitly avoiding TOON for tool-call arguments or code.

## Install (unpacked)

1. Open `chrome://extensions`, turn on **Developer mode**.
2. **Load unpacked** → pick this `extension/` folder.
3. Pin the icon. It ships **on** for all three sites.

Works in any Chromium browser (Chrome, Edge, Brave, Arc). No build step.

## Use

- Turn it on from the popup (and pick a mode: **caveman / ultracave / megacave**).
- Type and send as normal. The extension prepends the caveman directive and
  submits — the AI's replies come back terse.
- The on-page flame pill shows it's active; click it to turn off (or say
  `stop caveman` in chat). The stop command sends unchanged and turns the extension
  off across sites, like the popup switch.
- If you edit the draft, change chats, or turn the extension off while a send is
  waiting, automatic submission stops. Review the draft and send it yourself.

## How it works

- `src/directive.js` — the caveman skill, compacted into a `buildPrimer` /
  `buildReminder` text (pure, unit-tested; no chrome/DOM).
- `src/caveman.js` — content script: intercepts the send gesture (Enter or the
  send button) in the capture phase, prepends the directive via the editor's own
  input path, then re-fires the send. Resilient per-site selectors with
  fallbacks; never touches network requests or model replies.
- `src/background.js` — service worker: reflects the on/off state on the toolbar
  badge.

## Develop

```bash
npm ci                                # installs pinned Playwright tooling
npm run setup:browser                 # installs pinned Chromium once
npm test                              # pure directive + service-worker tests
npm run test:browser                  # Chromium content-script + popup journeys
npm run package                       # all tests + verified deterministic store zip
```
