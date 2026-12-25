// ==UserScript==
// @name         NZB Monkey Go Web Integration
// @namespace    https://github.com/Tensai75/nzb-monkey-go
// @version      1.0.0
// @description  Right-click an NZBLNK and send it to a running nzb-monkey-go web service.
// @match        *://*/*
// @grant        GM_getValue
// @grant        GM_setValue
// @grant        GM_registerMenuCommand
// @grant        GM_xmlhttpRequest
// @grant        GM_openInTab
// @grant        GM_addElement
// @connect      127.0.0.1
// @connect      localhost
// @connect      *
// @inject-into  content
// @run-at       document-idle
// ==/UserScript==

(function () {
  'use strict';

  const DEFAULT_SERVER = 'http://127.0.0.1:8085';
  const NZBLNK_PATTERN = /nzblnk:(?:\/\/)?\?[^\s<>"']+/i;
  let lastNzblnk = '';
  let menuHost = null;

  function configuredServer() {
    return String(GM_getValue('serverUrl', DEFAULT_SERVER) || DEFAULT_SERVER).replace(/\/+$/, '');
  }

  function configuredToken() {
    return String(GM_getValue('token', '') || '').trim();
  }

  function serviceUrl(path) {
    return configuredServer() + path;
  }

  function normalizeServerUrl(value) {
    const url = new URL(value.trim());
    if (url.protocol !== 'http:' && url.protocol !== 'https:') {
      throw new Error('only http and https URLs are supported');
    }
    url.hash = '';
    url.search = '';
    return url.toString().replace(/\/+$/, '');
  }

  function decodeOnce(value) {
    try {
      return decodeURIComponent(value);
    } catch (e) {
      return value;
    }
  }

  function trimNzblnk(value) {
    return value.replace(/[.,;!?)\]\}]+$/, '');
  }

  function extractNzblnk(text, exactDirect = false) {
    if (!text) return '';
    const value = String(text);
    const direct = value.match(NZBLNK_PATTERN);
    if (direct) {
      return exactDirect && direct.index === 0 ? direct[0] : trimNzblnk(direct[0]);
    }

    const url = (() => {
      try {
        return new URL(value);
      } catch (e) {
        return null;
      }
    })();
    if (url) {
      for (const parameter of url.searchParams.values()) {
        const nested = extractNzblnk(parameter, true);
        if (nested) return nested;
      }
      if (url.hash) {
        const nested = extractNzblnk(url.hash.slice(1), true);
        if (nested) return nested;
      }
    }

    const decoded = decodeOnce(value);
    if (decoded !== value) {
      const nested = decoded.match(NZBLNK_PATTERN);
      if (nested) return exactDirect && nested.index === 0 ? nested[0] : trimNzblnk(nested[0]);
    }
    return '';
  }

  function eventAnchor(event) {
    const path = typeof event.composedPath === 'function' ? event.composedPath() : [];
    for (const node of path) {
      if (node && node.tagName && node.tagName.toLowerCase() === 'a' && node.href) {
        return node;
      }
    }
    return event.target && event.target.closest ? event.target.closest('a[href]') : null;
  }

  function nzblnkFromEvent(event) {
    const candidates = [];
    const anchor = eventAnchor(event);
    if (anchor) {
      candidates.push({ text: anchor.href, exactDirect: true });
      candidates.push({ text: anchor.textContent });
      candidates.push({ text: anchor.title });
    }

    const selection = window.getSelection();
    if (selection) candidates.push({ text: selection.toString() });

    if (event.target && event.target.textContent && event.target.textContent.length < 2000) {
      candidates.push({ text: event.target.textContent });
    }

    for (const candidate of candidates) {
      const nzblnk = extractNzblnk(candidate.text, candidate.exactDirect);
      if (nzblnk) return nzblnk;
    }
    return '';
  }

  function hasHeaderParameter(nzblnk) {
    const queryStart = nzblnk.indexOf('?');
    if (queryStart < 0) return false;
    const header = new URLSearchParams(nzblnk.slice(queryStart + 1)).get('h');
    return Boolean(header && header.trim());
  }

  function nzblnkQuery(nzblnk) {
    const queryStart = nzblnk.indexOf('?');
    return {
      prefix: queryStart >= 0 ? nzblnk.slice(0, queryStart) : nzblnk,
      params: new URLSearchParams(queryStart >= 0 ? nzblnk.slice(queryStart + 1) : ''),
    };
  }

  function missingNzblnkData(nzblnk) {
    const { params } = nzblnkQuery(nzblnk);
    const hasGroups = params.getAll('g').some((group) => group.trim());
    const date = params.get('d');
    return {
      groups: !hasGroups,
      date: !(date && date.trim()),
    };
  }

  function splitGroups(value) {
    return String(value || '').split(/[\s,;]+/).map((group) => group.trim()).filter(Boolean);
  }

  function withManualNzblnkData(nzblnk, groupsValue, dateValue) {
    const { prefix, params } = nzblnkQuery(nzblnk);
    const groups = splitGroups(groupsValue);
    const date = String(dateValue || '').trim();
    let changed = false;

    if (groups.length) {
      params.delete('g');
      for (const group of groups) params.append('g', group);
      changed = true;
    }
    if (date) {
      params.set('d', date);
      changed = true;
    }
    return changed ? prefix + '?' + params.toString() : nzblnk;
  }

  function validDateInput(value) {
    if (/^[1-9]\d{9}$/.test(value)) return true;
    const match = /^([0-3]\d)\.([0-1]\d)\.((?:19|20)\d\d)$/.exec(value);
    if (!match) return false;
    const day = Number(match[1]);
    const month = Number(match[2]);
    const year = Number(match[3]);
    if (month < 1 || month > 12) return false;
    const date = new Date(year, month - 1, day);
    return date.getFullYear() === year && date.getMonth() === month - 1 && date.getDate() === day;
  }

  function closeMenu() {
    if (menuHost) {
      menuHost.remove();
      menuHost = null;
    }
  }

  function menuButton(label, onClick, closeOnClick = true, accessibleRole = 'menuitem') {
    const button = document.createElement('button');
    button.type = 'button';
    if (accessibleRole) button.setAttribute('role', accessibleRole);
    button.textContent = label;
    button.addEventListener('click', (event) => {
      if (!event.isTrusted) return;
      event.preventDefault();
      event.stopPropagation();
      if (closeOnClick) closeMenu();
      onClick();
    });
    return button;
  }

  const MENU_CSS = `
    .menu {
      position: fixed;
      width: 16rem;
      padding: .35rem;
      border: 1px solid rgba(128, 128, 128, .75);
      border-radius: .5rem;
      background: Canvas;
      color: CanvasText;
      box-shadow: 0 .25rem .75rem rgba(0, 0, 0, .22);
      font: 13px system-ui, sans-serif;
      z-index: 2147483647;
    }
    .centered {
      left: 50%;
      top: 50%;
      transform: translate(-50%, -50%);
    }
    .title {
      max-width: 20rem;
      overflow: hidden;
      padding: .35rem .5rem;
      color: GrayText;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .note {
      padding: .2rem .5rem .45rem;
      color: GrayText;
      line-height: 1.35;
    }
    .field {
      display: block;
      padding: .3rem .5rem;
    }
    .field span {
      display: block;
      margin-bottom: .2rem;
      color: GrayText;
    }
    input {
      box-sizing: border-box;
      width: 100%;
      padding: .4rem .45rem;
      border: 1px solid rgba(128, 128, 128, .8);
      border-radius: .3rem;
      background: Field;
      color: FieldText;
      font: inherit;
    }
    .error {
      display: none;
      padding: .25rem .5rem;
      color: #b91c1c;
    }
    button {
      display: block;
      width: 100%;
      padding: .45rem .6rem;
      border: 0;
      border-radius: .3rem;
      background: transparent;
      color: inherit;
      cursor: pointer;
      font: inherit;
      text-align: left;
    }
    button:hover, button:focus { background: rgba(0, 120, 215, .18); outline: none; }
    button:hover, button:focus { background: color-mix(in srgb, Highlight 25%, transparent); }
  `;

  function createMenuShell(position, accessibleRole = 'menu') {
    closeMenu();

    menuHost = document.createElement('div');
    const shadow = menuHost.attachShadow({ mode: 'closed' });
    let style;
    if (typeof GM_addElement === 'function') {
      style = GM_addElement(shadow, 'style', { textContent: MENU_CSS });
    } else {
      style = document.createElement('style');
      style.textContent = MENU_CSS;
    }

    const menu = document.createElement('div');
    menu.className = 'menu';
    menu.setAttribute('role', accessibleRole);
    if (position) {
      menu.style.left = position.x + 'px';
      menu.style.top = position.y + 'px';
    } else {
      menu.classList.add('centered');
    }

    if (style.parentNode !== shadow) shadow.appendChild(style);
    shadow.appendChild(menu);
    menuHost.style.position = 'fixed';
    menuHost.style.left = '0';
    menuHost.style.top = '0';
    menuHost.style.zIndex = '2147483647';
    document.documentElement.appendChild(menuHost);

    if (position) {
      requestAnimationFrame(() => {
        const rect = menu.getBoundingClientRect();
        if (rect.right > window.innerWidth) menu.style.left = Math.max(0, window.innerWidth - rect.width - 8) + 'px';
        if (rect.bottom > window.innerHeight) menu.style.top = Math.max(0, window.innerHeight - rect.height - 8) + 'px';
      });
    }
    return menu;
  }

  function showMenu(x, y, nzblnk) {
    const menu = createMenuShell({ x, y });
    const missing = missingNzblnkData(nzblnk);
    const needsCompletion = missing.groups || missing.date;

    const title = document.createElement('div');
    title.className = 'title';
    title.textContent = needsCompletion ? 'NZBLNK found - data missing' : 'NZBLNK found';
    menu.appendChild(title);
    menu.appendChild(menuButton(
      needsCompletion ? 'Complete and send' : 'Send to nzb-monkey-go',
      () => sendNzblnk(nzblnk, { x, y }),
    ));
    menu.appendChild(menuButton('Copy NZBLNK', () => copyText(nzblnk)));
    menu.appendChild(menuButton('Open web interface', openWebInterface));
    menu.appendChild(menuButton('Cancel', () => {}));

    requestAnimationFrame(() => {
      const firstButton = menu.querySelector('button');
      if (firstButton) firstButton.focus();
    });
  }

  function addCompletionField(menu, labelText, placeholder) {
    const label = document.createElement('label');
    label.className = 'field';
    const caption = document.createElement('span');
    caption.textContent = labelText;
    const input = document.createElement('input');
    input.type = 'text';
    input.placeholder = placeholder;
    label.appendChild(caption);
    label.appendChild(input);
    menu.appendChild(label);
    return input;
  }

  function showCompletionMenu(nzblnk, missing, position) {
    const menu = createMenuShell(position, 'dialog');
    menu.setAttribute('aria-label', 'Complete NZBLNK');

    const title = document.createElement('div');
    title.className = 'title';
    title.textContent = 'Complete NZBLNK';
    menu.appendChild(title);

    const note = document.createElement('div');
    note.className = 'note';
    note.textContent = 'This link is missing direct-search data. Empty fields leave the link unchanged.';
    menu.appendChild(note);

    const groupsInput = missing.groups
      ? addCompletionField(menu, 'Group(s), separated by commas or spaces', 'alt.binaries.example')
      : null;
    const dateInput = missing.date
      ? addCompletionField(menu, 'Date', 'DD.MM.YYYY or Unix timestamp')
      : null;

    const error = document.createElement('div');
    error.className = 'error';
    menu.appendChild(error);

    const submit = () => {
      const groups = groupsInput ? groupsInput.value : '';
      const date = dateInput ? dateInput.value.trim() : '';
      if (date && !validDateInput(date)) {
        error.textContent = 'Use DD.MM.YYYY or a 10-digit Unix timestamp as date.';
        error.style.display = 'block';
        dateInput.focus();
        return;
      }
      closeMenu();
      submitNzblnk(withManualNzblnkData(nzblnk, groups, date));
    };
    menu.addEventListener('keydown', (event) => {
      if (!event.isTrusted) return;
      if (event.key === 'Enter' && event.target.tagName === 'INPUT') {
        event.preventDefault();
        submit();
      }
    });
    menu.appendChild(menuButton('Send', submit, false, null));
    menu.appendChild(menuButton('Cancel', () => {}, true, null));

    requestAnimationFrame(() => {
      const firstInput = menu.querySelector('input');
      if (firstInput) firstInput.focus();
    });
  }

  function toastRoot() {
    let host = document.getElementById('nzb-monkey-go-toast-root');
    if (host) return host;
    host = document.createElement('div');
    host.id = 'nzb-monkey-go-toast-root';
    host.style.position = 'fixed';
    host.style.right = '1rem';
    host.style.bottom = '1rem';
    host.style.zIndex = '2147483647';
    document.documentElement.appendChild(host);
    return host;
  }

  function toast(message, kind) {
    const root = toastRoot();
    const note = document.createElement('div');
    note.textContent = message;
    note.style.maxWidth = '24rem';
    note.style.marginTop = '.5rem';
    note.style.padding = '.65rem .8rem';
    note.style.borderRadius = '.45rem';
    note.style.background = kind === 'error' ? '#b91c1c' : kind === 'success' ? '#166534' : '#334155';
    note.style.color = '#fff';
    note.style.boxShadow = '0 .35rem 1rem rgba(0,0,0,.35)';
    note.style.font = '13px system-ui, sans-serif';
    root.appendChild(note);
    setTimeout(() => {
      note.remove();
      if (!root.childElementCount) root.remove();
    }, 5000);
  }

  function responseData(response) {
    if (response.response && typeof response.response === 'object') return response.response;
    try {
      return JSON.parse(response.responseText || '{}');
    } catch (e) {
      return {};
    }
  }

  function sendNzblnk(nzblnk, position) {
    nzblnk = String(nzblnk || '').trim();
    if (!nzblnk) {
      toast('No NZBLNK found. Right-click an NZBLNK link or select NZBLNK text first.', 'error');
      return;
    }
    if (!hasHeaderParameter(nzblnk)) {
      toast('This NZBLNK has no h parameter and would be rejected by the service.', 'error');
      return;
    }

    const missing = missingNzblnkData(nzblnk);
    if (missing.groups || missing.date) {
      showCompletionMenu(nzblnk, missing, position);
      return;
    }
    submitNzblnk(nzblnk);
  }

  function submitNzblnk(nzblnk) {
    const headers = { 'Content-Type': 'application/json' };
    const token = configuredToken();
    if (token) headers.Authorization = 'Bearer ' + token;

    toast('Sending NZBLNK to nzb-monkey-go...', 'info');
    GM_xmlhttpRequest({
      method: 'POST',
      url: serviceUrl('/api/jobs'),
      headers,
      data: JSON.stringify({ nzblnk }),
      responseType: 'json',
      timeout: 15000,
      onload(response) {
        const data = responseData(response);
        if (response.status === 202) {
          toast('NZBLNK queued as job ' + (data.id || '?'), 'success');
        } else if (response.status === 401) {
          toast('Unauthorized. Set the web service access token in the script menu.', 'error');
        } else {
          toast('Submit failed (' + response.status + '): ' + (data.error || response.statusText || 'unknown error'), 'error');
        }
      },
      onerror() {
        toast('Could not reach ' + configuredServer(), 'error');
      },
      ontimeout() {
        toast('The web service did not answer in time.', 'error');
      },
    });
  }

  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(
        () => toast('NZBLNK copied.', 'success'),
        () => toast('Could not access the clipboard.', 'error'),
      );
      return;
    }
    const area = document.createElement('textarea');
    area.value = text;
    area.style.position = 'fixed';
    area.style.opacity = '0';
    document.documentElement.appendChild(area);
    area.select();
    try {
      document.execCommand('copy');
      toast('NZBLNK copied.', 'success');
    } catch (e) {
      toast('Could not access the clipboard.', 'error');
    }
    area.remove();
  }

  function openWebInterface() {
    const url = configuredServer() + '/';
    if (typeof GM_openInTab === 'function') {
      GM_openInTab(url, { active: true });
    } else {
      window.open(url, '_blank', 'noopener');
    }
  }

  function configureServer() {
    const input = window.prompt(
      'Base URL of the nzb-monkey-go web service (without /api):',
      configuredServer(),
    );
    if (input === null) return;
    try {
      GM_setValue('serverUrl', normalizeServerUrl(input));
      toast('Web service URL saved: ' + configuredServer(), 'success');
    } catch (e) {
      toast('Invalid URL: ' + e.message, 'error');
    }
  }

  function configureToken() {
    const input = window.prompt(
      'Access token for the web service. Leave empty to clear it. The existing token is not shown.',
      '',
    );
    if (input === null) return;
    GM_setValue('token', input.trim());
    toast(input.trim() ? 'Access token saved.' : 'Access token cleared.', 'success');
  }

  window.addEventListener('contextmenu', (event) => {
    if (!event.isTrusted || event.shiftKey) return;
    const nzblnk = nzblnkFromEvent(event);
    if (!nzblnk) return;
    lastNzblnk = nzblnk;
    event.preventDefault();
    event.stopPropagation();
    showMenu(event.clientX, event.clientY, nzblnk);
  }, true);

  window.addEventListener('mousedown', (event) => {
    if (menuHost && event.target !== menuHost && !event.composedPath().includes(menuHost)) closeMenu();
  }, true);
  window.addEventListener('keydown', (event) => {
    if (event.key === 'Escape') closeMenu();
  }, true);
  window.addEventListener('scroll', closeMenu, true);
  window.addEventListener('resize', closeMenu);

  GM_registerMenuCommand('Send last right-clicked NZBLNK', () => {
    sendNzblnk(lastNzblnk || extractNzblnk(window.getSelection() && window.getSelection().toString()));
  });
  GM_registerMenuCommand('Configure server URL', configureServer);
  GM_registerMenuCommand('Set or clear access token', configureToken);
  GM_registerMenuCommand('Open web interface', openWebInterface);
})();
