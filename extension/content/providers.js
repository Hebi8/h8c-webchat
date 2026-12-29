"use strict";

(() => {
  // Supports both Gemini's classic Quill editor and rollout React Lexical editor
  // (explicitly skipping `.children-not-ready` during transient Lexical mount).
  const sites = {
    gemini: {
      editor:
        '[data-lexical-editor="true"][contenteditable="true"]:not(.children-not-ready), rich-textarea [contenteditable="true"]:not(.children-not-ready), .ql-editor[contenteditable="true"], textarea[aria-label*="prompt" i]',
      send: 'button.send-button, .send-button-container button, button[data-test-id="send-button"]',
      profile:
        'a[href*="accounts.google.com/SignOutOptions"], [aria-label*="Google Account" i], [aria-label*="Google 账号"], [aria-label*="Google 帐号"], [aria-label*="Google 帳戶"], [aria-label*="Google アカウント"]',
      user: "user-query",
      assistant: "model-response",
      userBody: ".query-text",
      userFallback: ".query-content",
    },
    chatgpt: {
      editor:
        '[data-composer-markdown][contenteditable="true"], [data-composer-input] [contenteditable="true"], [data-composer-input][contenteditable="true"], form[data-composer-placement] .ProseMirror[contenteditable="true"], [data-thread-find-composer] .ProseMirror[contenteditable="true"], [data-chatgpt-composer] .ProseMirror[contenteditable="true"], #prompt-textarea[contenteditable="true"], #prompt-textarea, [data-testid="composer-text-input"] [contenteditable="true"], textarea[name="prompt-textarea"]',
      send: 'button[data-composer-primary-action][type="submit"]:not([data-testid="stop-button"]), form[data-composer-placement] button[type="submit"]:not([data-testid="stop-button"]), [data-chatgpt-composer] button[type="submit"]:not([data-testid="stop-button"]), form:has([data-composer-input]) button[type="submit"]:not([data-testid="stop-button"]), button[data-testid="send-button"], button#composer-submit-button:not([data-testid="stop-button"])',
      profile:
        'button[aria-label*="profile menu" i], button[aria-label*="个人资料菜单"], button[aria-label*="個人資料"], button[aria-label*="プロフィール メニュー"], button[aria-label*="プロフィールメニュー"], [data-testid="accounts-profile-button"], [data-testid="profile-button"], [data-testid="user-menu-button"], [data-testid="profile-menu-button"]',
      user: '[data-accepted-prompt-id], [data-message-author-role="user"]',
      assistant: '[data-chatgpt-assistant-response], [data-message-author-role="assistant"]',
      userBody: "[data-user-message-bubble] .whitespace-pre-wrap",
      userFallback: "[data-user-message-bubble], .whitespace-pre-wrap",
    },
    claude: {
      editor: '[data-testid="chat-input"][contenteditable="true"], .ProseMirror[contenteditable="true"], textarea[data-testid="chat-input"]',
      send: 'button[data-testid="chat-input-send"], button[data-testid="send-button"], button[aria-label="Send Message" i]',
      profile:
        'nav button[data-look="account"], [data-testid="user-menu-button"], [data-testid="account-menu-button"], [data-testid="profile-button"], button[aria-label*="account menu" i]',
      user: '[data-testid="user-message"]',
      assistant: '[data-testid="assistant-message"], .font-claude-response, .font-claude-response-body',
      userBody: ".whitespace-pre-wrap, pre",
    },
  };

  const commonSend =
    'button[aria-label="Send" i], button[aria-label="Send prompt" i], button[aria-label="Send message" i], button[aria-label="发送"], button[aria-label="发送消息"], button[aria-label="发送提示"], button[aria-label="送信"]';

  const visible = (node) =>
    !node.hidden && node.checkVisibility({ visibilityProperty: true, opacityProperty: true });

  function blockText(node) {
    let value = "";
    let afterBlock = false;
    for (const child of node.childNodes) {
      if (child.nodeType === 1) {
        if (child.hidden || child.getAttribute("aria-hidden") === "true") continue;
        if (child.tagName === "BR") {
          value += "\n";
          afterBlock = false;
          continue;
        }
      } else if (child.nodeType !== 3) continue;
      const block = /^(P|DIV|PRE|LI|UL|OL|BLOCKQUOTE|H[1-6])$/.test(child.tagName);
      if ((block || afterBlock) && value && !value.endsWith("\n")) value += "\n";
      value += child.nodeType === 3 ? child.textContent : blockText(child);
      afterBlock = block;
    }
    return value;
  }

  function text(node) {
    return node.innerText?.trim() || (node.childElementCount ? blockText(node) : node.textContent || "").trim();
  }

  const firstVisible = (root, selector) => [...root.querySelectorAll(selector)].find(visible);

  const planSuffix =
    /(?:^|\s*[·•・|]\s*|\s+)(?:free|plus|pro|max|team|business|enterprise|edu|go|ultra)(?:\s+plan)?$/i;
  const loadingText =
    /^(?:loading|(?:profile|account) (?:is )?loading|(?:正在)?(?:加[载載]|載入)|(?:プロフィール|アカウント)?(?:を)?(?:読み込み中|読み込んで|ロード中|ロードして))/i;

  function cleanProfileName(line) {
    const name = line
      .normalize("NFKC")
      .replace(/[\p{Co}\p{Cc}\p{Cf}\p{So}\uFE0E\uFE0F]/gu, "")
      .trim()
      .replace(planSuffix, "")
      .trim();
    if (
      name.length > 64 ||
      !/[\p{L}\p{N}]/u.test(name) ||
      loadingText.test(name) ||
      /^[A-Z]{1,2}$/.test(name) ||
      /^(open |profile|account|settings|menu|用户菜单|打开|设置|プロフィールメニュー)/i.test(name)
    ) {
      return "";
    }
    return name;
  }

  function accountSignal(provider, path, root = document) {
    const buttons = root.querySelectorAll(sites[provider].profile);
    const menu = root.querySelector(
      '[data-testid="user-menu"], [data-testid="account-menu"], [data-testid="profile-menu"]',
    );
    const slotMatch = provider === "gemini" && path.match(/^\/u\/(\d+)(?:\/|$)/);
    const fallback = slotMatch ? `u${slotMatch[1]}` : "default";
    let name = "";
    let userID = "";
    let email = "";

    for (const el of [...buttons, menu]) {
      if (!el) continue;
      userID ||= el.getAttribute("data-account-id") || el.getAttribute("data-user-id") || "";
      if (el.getAttribute("aria-busy") === "true") continue;
      let caption = el;
      if (provider === "chatgpt" && el.nextElementSibling?.classList.contains("pointer-events-none")) {
        caption = el.nextElementSibling;
      } else if (provider === "claude" && el.getAttribute("data-look") === "account") {
        caption = el.querySelector(":scope > span") || el;
      }
      const lines = text(caption).split("\n");
      const labels = [el.getAttribute("aria-label"), el.getAttribute("title"), ...lines];
      email ||= labels.join(" ").match(/[\w.+-]+@[\w.-]+\.[a-z]{2,}/i)?.[0] || "";
      if (el !== menu) name ||= lines.map(cleanProfileName).find(Boolean) || "";
    }

    const cleanEmail = email.toLowerCase();
    const raw = cleanEmail || userID || name;
    const kind = cleanEmail ? "email" : userID ? "id" : name ? "name" : "";
    const rawLabel = cleanEmail ? cleanEmail.split("@")[0] : name.includes("@") ? name.split("@")[0] : name;
    return { fallback, kind, raw, label: rawLabel.trim() };
  }

  function conversation(provider, path) {
    const patterns = {
      gemini: /^\/(?:u\/\d+\/)?(?:app|gem\/[^/]+)\/([^/]+)/,
      chatgpt: /\/c\/([^/]+)/,
      claude: /^\/chat\/([^/]+)/,
    };
    return path.match(patterns[provider])?.[1] || "";
  }

  function firstTurn(provider, path, historyNode, sent) {
    if (historyNode || sent || conversation(provider, path)) return false;
    switch (provider) {
      case "gemini":
        return /^\/(?:u\/\d+\/)?(?:app|gem\/[^/]+)?\/?$/.test(path);
      case "chatgpt":
        return /^\/(?:g\/[^/]+(?:\/project)?)?\/?$/.test(path);
      case "claude":
        return /^\/(?:new|project\/[^/]+)?\/?$/.test(path);
      default:
        return false;
    }
  }

  function completionOpen(editor) {
    return (
      Boolean(editor.closest("[aria-activedescendant]")?.getAttribute("aria-activedescendant")?.trim()) ||
      Boolean(firstVisible(document, '[role="listbox"], [role="menu"], .ql-mention-list-container, [data-tippy-root]'))
    );
  }

  const bubbleSelector = (site) =>
    site === sites.chatgpt ? `${site.user}, [data-user-message-bubble]` : site.user;

  function renderUserBubble(site, node) {
    let parts = [...node.querySelectorAll(site.userBody)];
    if (!parts.length && site.userFallback) parts = [...node.querySelectorAll(site.userFallback)];
    parts = parts.filter((part) => !parts.some((p) => p !== part && p.contains(part)));
    if (!parts.length) parts = [node];

    const bubble = site === sites.chatgpt ? node.querySelector("[data-user-message-bubble]") || node : node;
    const splitOpening = site === sites.claude && /<spine_context\b/i.test(node.textContent);
    return Spine.bubble(
      bubble,
      parts,
      (part) => {
        if (site === sites.gemini) {
          const lines = part.querySelectorAll(".query-text-line");
          if (lines.length) return Array.from(lines, (line) => line.textContent).join("\n");
        }
        if (part.tagName === "PRE") return blockText(part);
        if ((splitOpening && part.tagName === "P") || /^\s*<spine_context\b/i.test(part.textContent)) {
          return part.childElementCount ? blockText(part) : part.textContent;
        }
        return text(part);
      },
      true,
    );
  }

  function foldOpenings(provider, root = document) {
    const site = sites[provider];
    const selector = bubbleSelector(site);
    for (const node of root.querySelectorAll(selector)) {
      if (!node.parentElement?.closest(selector) && /<spine_context\b/i.test(node.textContent)) {
        renderUserBubble(site, node);
      }
    }
  }

  function foldChanges(provider, records) {
    const selector = bubbleSelector(sites[provider]);
    for (const record of records) {
      if (record.type === "attributes" && record.attributeName !== "data-user-message-bubble") continue;
      const el = record.target.nodeType === 1 ? record.target : record.target.parentElement;
      if (
        el?.closest(selector) ||
        [...record.addedNodes].some((n) => n.nodeType === 1 && /<spine_context\b/i.test(n.textContent))
      ) {
        foldOpenings(provider);
        return;
      }
    }
  }

  function readEditor(editor) {
    if (editor.tagName === "TEXTAREA") return editor.value;
    return editor.innerText;
  }

  function hasOpening(value) {
    return /^\s*<spine_context\b[^>]*>[\s\S]*?<\/spine_context>/i.test(value);
  }

  function setPlainEditorValue(editor, nextValue) {
    if (editor.tagName === "TEXTAREA") {
      const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value").set;
      setter.call(editor, nextValue);
      editor.setSelectionRange(editor.value.length, editor.value.length);
      editor.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "deleteContentBackward" }));
      return;
    }
    const doc = editor.ownerDocument;
    if (editor.getAttribute("data-lexical-editor") === "true" && typeof doc.execCommand === "function") {
      const sel = doc.getSelection();
      const range = doc.createRange();
      range.selectNodeContents(editor);
      sel.removeAllRanges();
      sel.addRange(range);
      if (doc.execCommand("insertText", false, nextValue)) return;
    }
    editor.textContent = nextValue;
    editor.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "deleteContentBackward" }));
  }

  // Rolls back an uncommitted `<spine_context>` prefix if an account switch or navigation cancels send after prepend.
  function removeOpeningPrefix(editor, xml) {
    if (!editor || !xml) return false;
    const current = readEditor(editor);
    const prefix = `${xml}\n\n`;
    if (current.startsWith(prefix)) {
      setPlainEditorValue(editor, current.slice(prefix.length));
      return true;
    }
    const stripped = current.replace(/^\s*<spine_context\b[^>]*>[\s\S]*?<\/spine_context>[ \t]*(?:\r?\n){1,2}/i, "");
    if (stripped !== current) {
      setPlainEditorValue(editor, stripped);
      return true;
    }
    return false;
  }

  function prepend(editor, xml) {
    const value = readEditor(editor);
    if (!xml || hasOpening(value)) return false;
    const prefix = `${xml}\n\n`;
    editor.focus();

    if (editor.tagName === "TEXTAREA") {
      const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value").set;
      setter.call(editor, prefix + value);
      editor.setSelectionRange(editor.value.length, editor.value.length);
      editor.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: prefix }));
      return true;
    }

    const doc = editor.ownerDocument;
    const isLexical = editor.getAttribute("data-lexical-editor") === "true";
    if (isLexical) {
      const sel = doc.getSelection();
      const range = doc.createRange();
      range.selectNodeContents(editor);
      range.collapse(true);
      sel.removeAllRanges();
      sel.addRange(range);
      if (typeof doc.execCommand === "function" && doc.execCommand("insertText", false, prefix)) {
        sel.collapse(editor, editor.childNodes.length);
        return true;
      }
    }

    const fragment = doc.createDocumentFragment();
    const paragraphs = editor.classList.contains("ql-editor") && editor.firstElementChild?.matches("p");
    for (const line of prefix.split("\n").slice(0, -1)) {
      if (paragraphs) {
        const p = doc.createElement("p");
        p.append(line || doc.createElement("br"));
        fragment.append(p);
      } else {
        fragment.append(line, doc.createElement("br"));
      }
    }
    const block = !paragraphs && editor.firstElementChild?.matches("p,div") ? editor.firstElementChild : editor;
    block.prepend(fragment);
    doc.getSelection()?.collapse(editor, editor.childNodes.length);
    editor.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: prefix }));
    return true;
  }

  Object.assign(Spine, {
    accountSignal,
    conversation,
    firstTurn,
    foldOpenings,
    foldChanges,
    completionOpen,
    readEditor,
    hasOpening,
    prepend,
    removeOpeningPrefix,
    editor: (provider) => firstVisible(document, sites[provider].editor),
    sendSelector: (provider) => `${sites[provider].send}, ${commonSend}`,
    firstMessage: (provider) =>
      document.querySelector(`${bubbleSelector(sites[provider])}, ${sites[provider].assistant}`),
    sendButton: (provider) => firstVisible(document, Spine.sendSelector(provider)),
  });
})();
