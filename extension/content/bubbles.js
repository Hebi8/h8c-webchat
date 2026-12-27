"use strict";

(() => {
  // Closed Shadow DOM projection folds `<spine_context>` into a 1-line summary chip
  // inside rendered user bubbles without mutating framework-owned light DOM nodes.
  const folds = new WeakMap();
  const views = new WeakMap();
  const openingPattern = /^\s*(<spine_context\b[^>]*>(?:[^\r\n]*|[\s\S]*?\n[ \t]*)<\/spine_context>)[ \t]*(?:\r?\n[ \t]*)+/i;
  const shadowHostTag = /^(?:ARTICLE|ASIDE|BLOCKQUOTE|BODY|DIV|FOOTER|H[1-6]|HEADER|MAIN|NAV|P|SECTION|SPAN)$/;

  function mount(node) {
    const root = node.attachShadow({ mode: "closed" });
    const css = new CSSStyleSheet();
    css.replaceSync(`
      [hidden] { display:none !important }
      button { font:inherit; font-size:12px; line-height:1.55; width:fit-content;
        box-sizing:border-box; max-width:100%; display:flex; align-items:center; gap:7px; padding:4px 9px; margin:0;
        border-radius:7px; cursor:pointer; white-space:nowrap; background:color-mix(in srgb,currentColor 5%,transparent);
        border:1px solid color-mix(in srgb,currentColor 8%,transparent); color:inherit }
      span { color:color-mix(in srgb,currentColor 56%,transparent); overflow:hidden; text-overflow:ellipsis }
      span:last-child { flex:none }
      button:hover span { color:inherit }
      pre { font:12px/1.6 ui-monospace,monospace; padding:10px; max-height:40vh; margin:7px 0 0; overflow:auto;
        border-radius:6px; background:color-mix(in srgb,currentColor 5%,transparent) }
      div { margin-top:7px }
      pre, div { white-space:pre-wrap; overflow-wrap:anywhere; text-align:start }
    `);
    const host = new CSSStyleSheet();
    root.adoptedStyleSheets = [css, host];

    const button = document.createElement("button");
    button.type = "button";
    const label = document.createElement("span");
    const action = document.createElement("span");
    button.append(label, action);
    const pre = document.createElement("pre");
    const body = document.createElement("div");

    function expand(open) {
      pre.hidden = !open;
      action.textContent = open ? "收起 ▾" : "展开 ▸";
      button.setAttribute("aria-expanded", String(open));
    }
    button.onclick = (event) => {
      event.stopPropagation();
      expand(pre.hidden);
    };
    const slot = document.createElement("slot");
    root.append(button, pre, body, slot);

    function restore() {
      host.replaceSync("");
      button.hidden = pre.hidden = body.hidden = true;
      slot.hidden = false;
    }
    function hide() {
      host.replaceSync(":host { display:none !important }");
      slot.hidden = true;
    }
    function display(xml, question) {
      host.replaceSync(":host(.query-text) { max-height:none !important }");
      slot.hidden = true;
      const scope =
        xml.match(/｜场域：([^｜\n]+)/)?.[1] ||
        xml.match(/^<spine_context\b[^>]*\bscope=["']([^"']+)/i)?.[1] ||
        "general";
      label.textContent = `● Spine context · ${scope} (${Array.from(xml).length}字)`;
      pre.textContent = xml;
      body.textContent = question;
      button.hidden = false;
      body.hidden = !question;
      expand(false);
    }
    restore();
    const view = { hide, restore, display };
    views.set(node, view);
    return view;
  }

  Spine.bubble = (node, parts, read, render) => {
    const entry = folds.get(node);
    if (entry) {
      if (!entry.observer.takeRecords().length) return entry.raw;
      entry.restore();
    }
    const texts = parts.map(read);
    const raw = texts.filter(Boolean).join("\n\n");
    if (!render) return raw;
    const match = raw.match(openingPattern);
    if (!match) return raw;

    const [header, xml] = match;
    const xmlEnd = header.trimEnd().length;

    // Claude sometimes renders plain user prompts inside a single `<pre>` child (`<pre>` cannot host a ShadowRoot).
    // Project onto the enclosing `<div>` bubble container when it wraps that single plain `<pre>`.
    let prefix = [];
    let end = 0;
    if (
      parts.length === 1 &&
      parts[0].tagName === "PRE" &&
      !parts[0].querySelector("code") &&
      shadowHostTag.test(node.tagName)
    ) {
      prefix = [node];
      end = raw.length;
    } else {
      for (const [i, part] of parts.entries()) {
        if (!texts[i]) continue;
        if (!shadowHostTag.test(part.tagName)) return raw;
        end += (end ? 2 : 0) + texts[i].length;
        prefix.push(part);
        if (end >= xmlEnd) break;
      }
    }
    if (prefix.length === 0) return raw;

    const projected = prefix.map((part) => views.get(part) || mount(part));
    for (const view of projected.slice(1)) view.hide();
    projected[0].display(xml, raw.slice(header.length, end));

    function restore() {
      observer.disconnect();
      folds.delete(node);
      for (const view of projected) view.restore();
    }
    const observer = new MutationObserver(restore);
    observer.observe(node, { subtree: true, childList: true, characterData: true });
    folds.set(node, { raw, observer, restore });
    return raw;
  };
})();
