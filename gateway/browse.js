// Runs in a world of its own inside a page: the page's scripts can't see or
// change it. It describes the page as a person would see it, with a number for
// everything they could use. Text that is hidden is left out, since that is
// where pages put instructions for agents.
(() => {
  const numbers = new WeakMap(), elements = new Map();
  let last = 0, changed = performance.now();
  new MutationObserver(() => { changed = performance.now(); })
    .observe(document, { subtree: true, childList: true, characterData: true, attributes: true });

  const skipped = new Set(['SCRIPT', 'STYLE', 'NOSCRIPT', 'TEMPLATE', 'SVG', 'HEAD', 'CANVAS', 'VIDEO', 'AUDIO']);
  const roles = new Set(['button', 'link', 'checkbox', 'radio', 'switch', 'tab', 'menuitem', 'menuitemcheckbox', 'menuitemradio', 'option', 'combobox', 'textbox', 'searchbox', 'slider', 'spinbutton', 'treeitem']);
  const tidy = text => (text || '').replace(/\s+/g, ' ').trim();
  const short = (text, size = 100) => text.length > size ? text.slice(0, size) + '…' : text;

  const seen = element => {
    if (element.closest('[aria-hidden="true"]') && !element.matches('input, select, textarea')) return false;
    if (!element.checkVisibility({ opacityProperty: true, visibilityProperty: true, contentVisibilityAuto: true })) return false;
    const box = element.getBoundingClientRect();
    if (box.right + scrollX < 0 || box.bottom + scrollY < 0) return false; // moved off the page
    const style = getComputedStyle(element);
    return !(style.overflow !== 'visible' && (box.width <= 1 || box.height <= 1)) && parseFloat(style.fontSize) >= 2;
  };

  const kind = element => {
    const role = element.getAttribute('role');
    if (roles.has(role)) return role;
    switch (element.tagName) {
      case 'A': return element.hasAttribute('href') ? 'link' : '';
      case 'BUTTON': case 'SUMMARY': return 'button';
      case 'SELECT': return 'choices';
      case 'TEXTAREA': return 'text field';
      case 'INPUT':
        if (element.type === 'hidden') return '';
        if (['checkbox', 'radio'].includes(element.type)) return element.type;
        if (['button', 'submit', 'reset', 'image'].includes(element.type)) return 'button';
        return ['text', 'search'].includes(element.type) ? 'text field' : element.type + ' field';
    }
    if (element.isContentEditable && !element.parentElement?.isContentEditable) return 'text field';
    // Something that only its own click handler makes a button.
    if (element.hasAttribute('onclick') || (element.tabIndex >= 0 && element.hasAttribute('tabindex') && getComputedStyle(element).cursor === 'pointer')) return 'button';
    return '';
  };

  // What a label says, without what is in the field it's around.
  const labelText = label => [...label.childNodes].map(n => n.nodeType === Node.TEXT_NODE ? n.data : n.matches?.('input, select, textarea, script, style') ? '' : n.querySelector?.('input, select, textarea') ? labelText(n) : n.innerText || '').join(' ');

  const name = element => {
    const by = (element.getAttribute('aria-labelledby') || '').split(/\s+/).map(id => id && element.getRootNode().getElementById?.(id)?.textContent).join(' ');
    const labels = [...(element.labels || [])].map(labelText).join(' ');
    const own = element.matches('input, select, textarea') ? (['submit', 'button', 'reset'].includes(element.type) ? element.value : '') : element.innerText;
    if (element.matches('a') && tidy(own)) return tidy(own);
    return tidy(element.getAttribute('aria-label')) || tidy(by) || tidy(labels) || tidy(own) || tidy(element.placeholder) ||
      tidy(element.title) || tidy(element.querySelector('img[alt], svg title')?.getAttribute?.('alt') || element.querySelector('svg title')?.textContent) || tidy(element.name);
  };

  const describe = element => {
    if (!numbers.has(element)) { numbers.set(element, ++last); elements.set(last, new WeakRef(element)); }
    const n = numbers.get(element), type = kind(element), states = [];
    if (element.disabled || element.getAttribute('aria-disabled') === 'true') states.push('disabled');
    for (const state of ['checked', 'selected', 'pressed', 'expanded']) {
      const value = element.getAttribute('aria-' + state) ?? (state === 'checked' && element.matches('[type=checkbox], [type=radio]') ? String(element.checked) : null);
      if (value === 'true') states.push(state);
      else if (value === 'false' && state !== 'selected') states.push('not ' + state);
    }
    if (element.required) states.push('required');
    if (element.matches(':invalid') && element.validationMessage && element.value) states.push('invalid: ' + element.validationMessage);
    let label = name(element);
    if (type === 'link') return `[${n}: ${short(label, 200) || new URL(element.href, location).pathname}]`;
    let line = `[${n} ${[type, ...states].join(', ')}: ${short(label)}`;
    if (type === 'choices') line += ' = ' + [...element.selectedOptions].map(o => tidy(o.text)).join(', ') + ' (of ' + short([...element.options].map(o => tidy(o.text)).join(' | '), 400) + ')';
    else if (element.type === 'password') line += element.value ? ' = (filled in)' : '';
    else if (/field$/.test(type)) line += ' = ' + JSON.stringify(short(element.value ?? tidy(element.innerText), 200));
    return line + ']';
  };

  const read = () => {
    const lines = [];
    let line = '', prefix = '';
    const end = () => { const text = tidy(line); if (text) lines.push(prefix + text); line = ''; prefix = ''; };
    const visit = node => {
      if (node.nodeType === Node.TEXT_NODE) { line += node.data; return; }
      if (node.nodeType !== Node.ELEMENT_NODE && node.nodeType !== Node.DOCUMENT_FRAGMENT_NODE) return;
      if (node.nodeType === Node.ELEMENT_NODE) {
        const tag = node.tagName.toUpperCase();
        if (skipped.has(tag)) return;
        if (tag === 'BR') { end(); return; }
        if (tag === 'IFRAME') {
          if (!seen(node) || node.offsetHeight < 30) return;
          end();
          let inner; try { inner = node.contentDocument?.body; } catch { }
          if (inner) visit(inner); else if (node.src) lines.push(`(Another site's page is embedded here: ${short(node.src, 300)})`);
          end(); return;
        }
        const type = kind(node), style = getComputedStyle(node);
        // Checkboxes are often hidden behind a drawn one: their label shows them.
        const boxed = node.matches('input[type=checkbox], input[type=radio]') && [...(node.labels || [])].some(seen);
        if (style.display !== 'contents' && !boxed && !seen(node)) {
          // Something in what is hidden this way can still be shown.
          if (style.visibility !== 'visible' && style.display !== 'none') for (const child of node.children) visit(child);
          return;
        }
        const block = !/^(inline|contents|ruby)/.test(style.display) && tag !== 'BUTTON' && !type;
        if (block && !/^table-cell/.test(style.display)) end();
        if (/^H[1-6]$/.test(tag)) prefix = '#'.repeat(+tag[1]) + ' ';
        else if (tag === 'LI') prefix = '- ';
        else if (tag === 'TD' || tag === 'TH') line += line.trim() ? ' | ' : '';
        if (tag === 'PRE') { end(); lines.push('```\n' + node.innerText.trimEnd() + '\n```'); return; }
        if (type) {
          if (isField(node)) end();
          line += ' ' + describe(node) + ' ';
          // A card that is one big link still has parts to use inside.
          for (const inner of node.querySelectorAll('button, input, select, textarea')) if (seen(inner)) line += describe(inner) + ' ';
          if (isField(node) || !/^inline/.test(style.display)) end();
          return;
        }
        if (tag === 'LABEL' && node.control && !node.querySelector('a, button') && !node.contains(node.control)) return; // it's in the field's name
        if (tag === 'LABEL' && node.control) { visit(node.control); return; }
        if (tag === 'IMG') { if (tidy(node.alt)) line += ` (picture: ${short(tidy(node.alt))}) `; return; }
        for (const child of tag === 'SLOT' && node.assignedNodes().length ? node.assignedNodes() : (node.shadowRoot || node).childNodes) visit(child);
        if (block && !/^table-cell/.test(style.display)) end();
        return;
      }
      for (const child of node.childNodes) visit(child);
    };
    // While a dialog is open, the page behind it can't be used.
    const dialog = [...document.querySelectorAll('dialog[open], [role=dialog][aria-modal=true], [role=alertdialog]')].filter(seen).pop();
    if (dialog) { lines.push('(A dialog is open. It covers the page.)'); visit(dialog); end(); }
    else if (document.body) visit(document.body);
    end();
    const below = document.documentElement.scrollHeight - innerHeight - scrollY;
    return { title: document.title, url: location.href, lines, below: below > 200 };
  };

  // Every element, also in the parts and frames that pages keep apart.
  const everything = function* (root = document) {
    for (const element of root.querySelectorAll('*')) {
      yield element;
      if (element.shadowRoot) yield* everything(element.shadowRoot);
      let inner = null;
      try { inner = element.tagName === 'IFRAME' && element.contentDocument; } catch { }
      if (inner) yield* everything(inner);
    }
  };

  const isField = element => / field$|^(choices|textbox|searchbox|combobox|slider|spinbutton)$/.test(kind(element));

  // Splits "Email me@example.com" where the name of a field ends.
  const split = (what, value) => {
    if (/^\d+$/.test(what)) return [what, value];
    const text = what + ' ' + value;
    const called = [...everything()].filter(isField).map(name).filter(n => n && text.toLowerCase().startsWith(n.toLowerCase())).sort((a, b) => b.length - a.length)[0];
    return called ? [called, text.slice(called.length).trim()] : [what, value];
  };

  const find = (what, usable = kind) => {
    if (/^\d+$/.test(what)) {
      const element = elements.get(+what)?.deref();
      if (!element?.isConnected) throw new Error(`there is no ${what} on the page. The numbers are below`);
      return element;
    }
    const wanted = tidy(what).toLowerCase();
    const all = [...everything()].filter(e => usable(e) && (seen(e) || e.labels?.length)).map(e => [e, name(e).toLowerCase()]);
    const match = all.find(([, n]) => n === wanted) || all.find(([, n]) => n.startsWith(wanted)) || all.find(([, n]) => n.includes(wanted));
    if (!match) throw new Error(`nothing on the page to use is called "${what}"`);
    return match[0];
  };

  globalThis.browse = {
    read,
    quiet: () => performance.now() - changed,
    // Where to click, or what is in the way.
    point: what => {
      let element = find(what);
      if (element.disabled) throw new Error(`"${name(element)}" is disabled`);
      element.scrollIntoView({ block: 'center', behavior: 'instant' });
      let box = [...element.getClientRects()].find(r => r.width > 1 && r.height > 1);
      if (!box || !seen(element)) {
        const label = [...(element.labels || [])].find(seen);
        if (!label) { element.click(); return null; }
        element = label; box = label.getBoundingClientRect();
      }
      let x = box.x + box.width / 2, y = box.y + box.height / 2, frame = element.ownerDocument.defaultView;
      const root = element.getRootNode(), hit = (root.elementFromPoint ? root : element.ownerDocument).elementFromPoint(x, y);
      if (hit && !element.contains(hit) && !hit.contains(element) && ![...(element.labels || [])].some(l => l.contains(hit))) {
        const cover = hit.closest('dialog, [role=dialog], [class*=modal i], [class*=overlay i], [class*=banner i], [class*=consent i]') || hit;
        throw new Error(`something covers it: "${short(tidy(cover.innerText) || cover.tagName.toLowerCase(), 200)}". Close that first`);
      }
      while (frame !== globalThis && frame.frameElement) { const f = frame.frameElement.getBoundingClientRect(); x += f.x; y += f.y; frame = frame.parent; }
      return { x, y, file: element.type === 'file' };
    },
    // Gets a field ready to type in. Returns what to type, or null if it's done.
    focus: (what, value, exact) => {
      if (!exact) [what, value] = split(what, value);
      const element = find(what, isField);
      if (element.tagName === 'SELECT') { browse.select(what, value, true); return null; }
      if (element.disabled || element.readOnly) throw new Error(`"${name(element)}" can't be changed`);
      element.scrollIntoView({ block: 'center', behavior: 'instant' });
      if (element.matches('input[type=date], input[type=time], input[type=month], input[type=week], input[type=datetime-local], input[type=color], input[type=range]')) {
        element.value = value;
        element.dispatchEvent(new Event('input', { bubbles: true })); element.dispatchEvent(new Event('change', { bubbles: true }));
        if (element.value !== value) throw new Error(`"${name(element)}" doesn't take "${value}"`);
        return null;
      }
      if (!element.matches('input, textarea') && !element.isContentEditable) {
        const inner = element.querySelector('input, textarea, [contenteditable]');
        if (!inner) throw new Error(`"${name(element)}" isn't a field to fill in`);
        inner.focus(); inner.select?.(); return value;
      }
      element.focus();
      if (element.select) element.select(); else getSelection().selectAllChildren(element);
      return value;
    },
    select: (what, value, exact) => {
      if (!exact) [what, value] = split(what, value);
      const element = find(what, isField);
      if (element.tagName !== 'SELECT') throw new Error(`"${name(element)}" isn't a list of choices. Click it, then click the choice`);
      const wanted = tidy(value).toLowerCase(), options = [...element.options];
      const option = options.find(o => tidy(o.text).toLowerCase() === wanted) || options.find(o => o.value.toLowerCase() === wanted) || options.find(o => tidy(o.text).toLowerCase().includes(wanted));
      if (!option) throw new Error(`it has no choice "${value}", only ${short(options.map(o => tidy(o.text)).join(' | '), 1000)}`);
      element.focus(); element.value = option.value; option.selected = true;
      element.dispatchEvent(new Event('input', { bubbles: true })); element.dispatchEvent(new Event('change', { bubbles: true }));
    },
    scroll: () => {
      let target = document.scrollingElement;
      if (target.scrollHeight <= innerHeight + 10) for (const e of document.querySelectorAll('*')) if (e.scrollHeight > e.clientHeight + 100 && e.clientHeight > innerHeight / 2 && /auto|scroll/.test(getComputedStyle(e).overflowY)) target = e;
      target.scrollTo({ top: target.scrollHeight, behavior: 'instant' });
    },
  };
})()
