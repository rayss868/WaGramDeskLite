//go:build windows

package app

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	webview2 "github.com/jchv/go-webview2"
)

// agentRequestTimeout bounds how long a Go->JS call waits for the page.
const agentRequestTimeout = 8 * time.Second
// agentRequestTimeoutLong bounds long-running agent calls (media upload and
// send polling can legitimately take tens of seconds).
const agentRequestTimeoutLong = 60 * time.Second

var (
	agentMu      sync.Mutex
	agentPending = map[string]chan string{}
	agentSeq     int64
)

// jsQuote renders s as a JavaScript string literal.
func jsQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// agentReply resolves a pending Go->JS request. The injected script calls the
// bound function of this name with the request id and its JSON result.
func agentReply(id, result string) {
	agentMu.Lock()
	ch := agentPending[id]
	delete(agentPending, id)
	agentMu.Unlock()
	if ch != nil {
		ch <- result
	}
}

// callAgent asks the page's injected agent to run fn with args and waits for
// its JSON result. It must not be called from the UI thread.
func callAgent(w webview2.WebView, fn string, args any) (json.RawMessage, error) {
	return callAgentWithTimeout(w, fn, args, agentRequestTimeout)
}

// callAgentLong is callAgent with the long request timeout, for operations
// that legitimately take tens of seconds (media upload + send polling).
func callAgentLong(w webview2.WebView, fn string, args any) (json.RawMessage, error) {
	return callAgentWithTimeout(w, fn, args, agentRequestTimeoutLong)
}

func callAgentWithTimeout(w webview2.WebView, fn string, args any, timeout time.Duration) (json.RawMessage, error) {
	id := strconv.FormatInt(atomic.AddInt64(&agentSeq, 1), 10)
	ch := make(chan string, 1)
	agentMu.Lock()
	agentPending[id] = ch
	agentMu.Unlock()

	payload, err := json.Marshal(args)
	if err != nil {
		agentMu.Lock()
		delete(agentPending, id)
		agentMu.Unlock()
		return nil, err
	}
	js := "window.wagramAgent && window.wagramAgent.call(" +
		jsQuote(id) + "," + jsQuote(fn) + "," + jsQuote(string(payload)) + ");"
	w.Dispatch(func() { w.Eval(js) })

	select {
	case res := <-ch:
		return json.RawMessage(res), nil
	case <-time.After(timeout):
		agentMu.Lock()
		delete(agentPending, id)
		agentMu.Unlock()
		return nil, errors.New("agent request timed out")
	}
}

// agentScript is injected into every page. It exposes window.wagramAgent, a
// small RPC shim: Go calls wagramAgent.call(id, fn, argsJson); the page runs the
// matching AGENT function and answers via the bound wagramAgentReply(id, json).
const agentScript = `
(function () {
	if (window.wagramAgent) { return; }

	function q(sel) { try { return document.querySelector(sel); } catch (e) { return null; } }
	function qa(sel) { try { return Array.prototype.slice.call(document.querySelectorAll(sel)); } catch (e) { return []; } }
	function first(sels, scope) {
		for (var i = 0; i < sels.length; i++) { var el = scope ? scope.querySelector(sels[i]) : q(sels[i]); if (el) { return el; } }
		return null;
	}
	function all(sels) {
		for (var i = 0; i < sels.length; i++) { var els = qa(sels[i]); if (els.length) { return els; } }
		return [];
	}
	function txt(el) { return el ? (el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim() : ''; }
	// WhatsApp's chat rows expose an accessibility label like
	// "23 unread messages Marketplace 23". The current build runs the count
	// and the mute/bell icon ligature text straight into the name
	// ("101 unread messagesGeneralic-notifications-off101"), so strip the
	// leading "N unread message(s)", any trailing icon + repeated count, and
	// any stray variation selectors left behind by emoji in the name.
	function stripUnread(s) {
		s = (s || '').trim();
		var m = s.match(/^[\d,]+\s+unread\s+messages?\s*(.*)$/i);
		if (!m) { return s; }
		return m[1]
			.replace(/(?:\s*ic-[a-z0-9-]*)+\s*[\d,]*$/i, '')
			.replace(/\s+[\d,]+$/, '')
			.replace(/^[\s\uFE0E\uFE0F]+/, '')
			.replace(/[\s\uFE0E\uFE0F]+$/, '');
	}
	// The row's secondary cell packs the last-message preview together with the
// unread badge and the mute/read/media status icons. Those icons are drawn as
// ligatures ("ic-image", "ic-notifications-off", "wds-ic-read") whose text the
// cell's textContent picks up, running them into the preview. Clone the cell,
// drop the unread badge, and drop any element whose whole text is such a
// ligature, so only the real message text is left.
	function previewText(prevEl) {
		if (!prevEl) { return ''; }
		var clone = prevEl.cloneNode(true);
		var badges = clone.querySelectorAll('[data-testid="icon-unread-count"], .unread, .badge');
		for (var i = 0; i < badges.length; i++) {
			if (badges[i].parentNode) { badges[i].parentNode.removeChild(badges[i]); }
		}
		var els = clone.querySelectorAll('*');
		for (var j = els.length - 1; j >= 0; j--) {
			var t = (els[j].textContent || '').trim();
			if (/^(?:wds-)?ic-[a-z0-9-]+$/i.test(t) && els[j].parentNode) {
				els[j].parentNode.removeChild(els[j]);
			}
		}
		return stripUnread(txt(clone)).replace(/\s+/g, ' ').trim();
	}
	// WhatsApp selects a chat on pointer/mouse-down, not on a bare click, so a
	// synthetic click() alone is ignored. Dispatch the whole sequence and let
	// it bubble to the row's handler.
	function fireClick(el) {
		if (!el) { return; }
		try { el.scrollIntoView({ block: 'center' }); } catch (e) {}
		var opts = { bubbles: true, cancelable: true, view: window, detail: 1 };
		try { el.dispatchEvent(new PointerEvent('pointerdown', opts)); } catch (e) {}
		try { el.dispatchEvent(new MouseEvent('mousedown', opts)); } catch (e) {}
		try { el.dispatchEvent(new PointerEvent('pointerup', opts)); } catch (e) {}
		try { el.dispatchEvent(new MouseEvent('mouseup', opts)); } catch (e) {}
		try { el.dispatchEvent(new MouseEvent('click', opts)); } catch (e) {}
	}
	function host() { return location.host || ''; }
	function isWA() { return host().indexOf('whatsapp') !== -1; }
	function isTG() { return host().indexOf('telegram') !== -1; }

	function composer() {
		return first([
			'[data-testid="conversation-compose-box-input"]',
			'footer div[contenteditable="true"]',
			'#message-input div[contenteditable="true"]',
			'.input-field-input[contenteditable="true"]',
			'div[contenteditable="true"][role="textbox"]'
		]);
	}

	function setComposer(text, box) {
		box = box || composer();
		if (!box) { throw new Error('composer not found'); }
		box.focus();
		var sel = window.getSelection();
		var range = document.createRange();
		range.selectNodeContents(box);
		sel.removeAllRanges();
		sel.addRange(range);
		// Lexical does not honour the selection on execCommand('insertText'),
		// so leftover text gets appended to instead of replaced. Clear the box
		// explicitly before typing; the first pass is the keyboard path and
		// the second pass covers any residual DOM the editor left behind.
		try { document.execCommand('delete'); } catch (e) {}
		try { range.deleteContents(); } catch (e) {}
		if (boxText(box) !== '') { box.textContent = ''; }
		document.execCommand('insertText', false, text);
		// execCommand fires its own input event, which is enough for React to
		// enable the send button. Do not re-dispatch a synthetic event whose
		// data carries the text: Lexical reads event.data from it and inserts
		// the text a second time, turning "test" into "testtest".
		return true;
	}

	function sendButton(scope) {
		return first([
			'[data-testid="send"]',
			'button[aria-label="Send"]',
			'button[aria-label="Kirim"]',
			'button[aria-label="Send message"]',
			'button[aria-label="Kirim pesan"]',
			'span[data-icon="send"]',
			'button.send'
		], scope);
	}

	// WhatsApp's send button reacts to the full pointer sequence rather than a
	// bare click(), the same way its chat rows do. When no button is in the DOM
	// yet, fall back to a complete Enter press on the composer.
	function clickSend(box, scope) {
		var btn = sendButton(scope);
		if (btn) {
			fireClick(btn.closest('button') || btn);
			return true;
		}
		box = box || composer();
		if (box) {
			var opts = { key: 'Enter', code: 'Enter', keyCode: 13, which: 13, bubbles: true, cancelable: true };
			try { box.dispatchEvent(new KeyboardEvent('keydown', opts)); } catch (e) {}
			try { box.dispatchEvent(new KeyboardEvent('keypress', opts)); } catch (e) {}
			try { box.dispatchEvent(new KeyboardEvent('keyup', opts)); } catch (e) {}
			return true;
		}
		return false;
	}

	// The left-pane search filters the chat list and also surfaces contacts
	// you have never chatted with, which is how a chat below the fold (or a
	// brand-new one) becomes reachable. WhatsApp has changed this input
	// repeatedly, so try the known hooks first and then fall back to "the
	// contenteditable (or text input) that is not the composer".
	function searchBox() {
		var named = first([
			'[data-testid="chat-list-search"]',
			'#side div[contenteditable="true"][data-tab="3"]',
			'div[aria-label="Search input textbox"]',
			'input[aria-label="Search input textbox"]',
			'#side input[type="text"]',
			'#side input[type="search"]'
		]);
		if (named) { return named; }
		var comp = composer();
		var boxes = qa('div[contenteditable="true"]');
		for (var i = 0; i < boxes.length; i++) {
			if (boxes[i] !== comp) { return boxes[i]; }
		}
		var inputs = qa('input');
		for (var j = 0; j < inputs.length; j++) {
			var it = (inputs[j].type || '').toLowerCase();
			if (it === 'text' || it === 'search') { return inputs[j]; }
		}
		return null;
	}

	// Type into a contenteditable editor or a native text input. WhatsApp's
	// search is a plain <input> whose value must be written through the native
	// setter so React notices the change; the composer is a contenteditable
	// that takes execCommand. Returns what actually landed, for diagnostics.
	function setBoxText(box, text) {
		box.focus();
		if (box.tagName === 'INPUT' || box.tagName === 'TEXTAREA') {
			var proto = box.tagName === 'TEXTAREA' ? window.HTMLTextAreaElement.prototype : window.HTMLInputElement.prototype;
			var desc = Object.getOwnPropertyDescriptor(proto, 'value');
			if (desc && desc.set) { desc.set.call(box, text); } else { box.value = text; }
			box.dispatchEvent(new Event('input', { bubbles: true }));
			return boxText(box);
		}
		var sel = window.getSelection();
		var range = document.createRange();
		range.selectNodeContents(box);
		sel.removeAllRanges();
		sel.addRange(range);
		var ok = false;
		try { ok = document.execCommand('insertText', false, text); } catch (e) {}
		if (!ok || boxText(box) === '') {
			try {
				range.deleteContents();
				range.insertNode(document.createTextNode(text));
			} catch (e2) {
				box.textContent = text;
			}
			try { box.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: text })); } catch (e3) {}
		}
		return boxText(box);
	}

	function boxText(box, exact) {
		var v = box.value !== undefined ? box.value : (box.innerText || box.textContent || '');
		return exact ? (v || '') : (v || '').trim();
	}
	function composerEmpty(box) {
		if (box.value !== undefined) { return box.value === ''; }
		return !box.textContent && /^(?:\r?\n)?$/.test(boxText(box, true)) &&
			!box.querySelector('img, video, audio, canvas, [contenteditable="false"], br + br, p + p, p + div, div + p, div + div');
	}


	var contextNonce = '', contextSequence = 0, contextRoot = null, contextHeader = null, contextHref = '', contextName = '', contextObserver = null;
	function conversationElements() {
		var root = isTG() ? q('#MiddleColumn') : q('#main');
		var header = isTG() ? q('.MiddleHeader [data-testid="chat-header-info"] .fullName') || q('.MiddleHeader .title') : q('[data-testid="conversation-info-header-chat-title"]');
		var input = root && root.querySelector(isTG() ? '[data-testid="message-input"], #editable-message-text' : 'footer [contenteditable="true"]');
		return { root: root, header: header, input: input };
	}
	function attachmentPreview() {
		return q('[data-testid="attachment-send"], #editable-message-text-modal, [data-testid="media-caption-input"], div[aria-label="Add a caption"]');
	}

	// This token binds a mounted conversation within this page, not a permanent
	// chat ID. Title changes invalidate it even if the user navigates back.
	function conversationContext(allowAttachment) {
		function changed(records) {
			for (var i = 0; i < records.length; i++) {
				var record = records[i];
				if (contextHeader && (record.target === contextHeader || contextHeader.contains(record.target))) { contextSequence++; }
				for (var j = 0; j < record.removedNodes.length; j++) {
					var node = record.removedNodes[j];
					if (contextHeader && (node === contextHeader || (node.contains && node.contains(contextHeader)))) { contextSequence++; }
				}
			}
		}
		if (contextObserver) { changed(contextObserver.takeRecords()); }
		var elements = conversationElements(), root = elements.root, header = elements.header;
		var name = txt(header), href = location.href;
		if ((!isWA() && !isTG()) || !root || !header || !root.contains(header) || !elements.input || !name) {
			if (contextObserver) { contextObserver.disconnect(); contextObserver = null; }
			if (contextRoot || contextHeader) { contextSequence++; }
			contextRoot = contextHeader = null;
			return { version: 1, open: false, name: '', phone: '', context_id: '' };
		}
		if (!contextNonce) {
			try {
				var bytes = new Uint32Array(4); window.crypto.getRandomValues(bytes);
				for (var k = 0; k < bytes.length; k++) { contextNonce += ('00000000' + bytes[k].toString(16)).slice(-8); }
			} catch (e) { return { version: 1, open: false, name: '', phone: '', context_id: '' }; }
		}
		if (root !== contextRoot || header !== contextHeader || href !== contextHref || name !== contextName) {
			if (contextObserver) { contextObserver.disconnect(); }
			contextRoot = root; contextHeader = header; contextHref = href; contextName = name; contextSequence++;
			contextObserver = new MutationObserver(changed);
			contextObserver.observe(header, { childList: true, subtree: true, characterData: true });
			for (var ancestor = header.parentNode; ancestor; ancestor = ancestor.parentNode) {
				contextObserver.observe(ancestor, { childList: true });
			}
		}
		// New approval snapshots require an editable main composer without a preview.
		// An owned upload retains its bound context while its preview disables it.
		if (!allowAttachment && ((!elements.input.isContentEditable && elements.input.getAttribute('contenteditable') !== 'true') || attachmentPreview())) {
			return { version: 1, open: false, name: '', phone: '', context_id: '' };
		}
		return { version: 1, open: true, name: name, phone: phoneFromText(name), context_id: contextNonce + ':' + contextSequence };
	}

	var AGENT = {};

	AGENT.status = function () {
		return {
			service: isTG() ? 'telegram' : (isWA() ? 'whatsapp' : 'unknown'),
			ready: !!composer(),
			title: document.title,
			conversation_context: conversationContext()
		};
	};

	function chatRows() {
		return all([
			'#pane-side div[data-id]',
			'[data-testid="cell-frame-container"]',
			'#pane-side [role="listitem"]',
			'.chat-list .ListItem',
			'a.chat-item'
		]);
	}

	function chatName(row) {
		var el = row.querySelector('[data-testid="cell-frame-title"]') || row.querySelector('span[title]') || row.querySelector('.fullName') || row.querySelector('.title') || row.querySelector('.user-title');
		return stripUnread(txt(el));
	}

	function chatTitle() {
		if (isTG()) { return q('.MiddleHeader [data-testid="chat-header-info"] .fullName') || q('.MiddleHeader .title'); }
		return q('[data-testid="conversation-info-header-chat-title"]');
	}

	// A missing selection marker is unknown. Never match "inactive" as "active".
	function chatActive(row, headerName) {
		var marker = row.hasAttribute('aria-selected') ? row : row.closest('[role="row"][aria-selected], [role="listitem"][aria-selected]');
		var selected = marker ? marker.getAttribute('aria-selected') : null;
		if (selected === 'false') { return false; }
		var active = selected === 'true' || /(^|\s)(active|selected)(\s|$)/.test('' + row.className);
		if (!active || !headerName || chatName(row).toLowerCase() !== headerName.toLowerCase()) { return null; }
		return true;
	}

	AGENT.list_chats = function () {
		var rows = chatRows();
		var headerName = currentChat().name;
		var out = [];
		for (var i = 0; i < rows.length && i < 200; i++) {
			var r = rows[i];
			var prevEl = r.querySelector('[data-testid="cell-frame-secondary"]') || r.querySelector('.preview') || r.querySelector('.last-message');
			var unreadEl = r.querySelector('[data-testid="icon-unread-count"]') || r.querySelector('.unread') || r.querySelector('.badge');
			var idAttr = r.getAttribute('data-id');
			if (!idAttr && r.closest) {
				var anc = r.closest('[data-id]');
				if (anc) { idAttr = anc.getAttribute('data-id'); }
			}
			if (!idAttr) {
				var idNode = r.querySelector('[data-id]');
				if (idNode) { idAttr = idNode.getAttribute('data-id'); }
			}
			var av = r.querySelector(isTG() ? '.avatar-wrapper .Avatar img' : 'img');
			var name = chatName(r);
			out.push({
				name: name,
				preview: previewText(prevEl),
				unread: txt(unreadEl),
				id: idAttr || '',
				phone: phoneFromText(name),
				avatar: av ? av.getAttribute('data-plain-text') || av.src || '' : '',
				active: chatActive(r, headerName)
			});
		}
		return { chats: out };
	};

	// Report chats that currently carry an unread badge: name, preview of the
	// newest message, and unread count. The Go side diffs this against what it
	// already saw and fires webhooks only for the deltas.
	AGENT.incoming_events = function () {
		var r = AGENT.list_chats();
		var out = [];
		var chats = (r && r.chats) || [];
		for (var i = 0; i < chats.length; i++) {
			out.push({
				id: chats[i].id || '',
				name: chats[i].name,
				preview: chats[i].preview,
				phone: chats[i].phone || '',
				avatar: chats[i].avatar || '',
				unread: parseInt(chats[i].unread, 10) || 0
			});
		}
		return { chats: out };
	};

	// Prefer a unique exact name, then a unique substring in the rendered list.
	// A dispatched click is not success until the target conversation mounts.
	AGENT.open_chat = function (args) {
		var want = (args && args.name) ? String(args.name).trim().toLowerCase() : '';
		if (!want) { throw new Error('name required'); }
		var rows = chatRows(), exact = [], partial = [];
		for (var i = 0; i < rows.length; i++) {
			var name = chatName(rows[i]).toLowerCase();
			if (name === want) { exact.push(rows[i]); }
			else if (name.indexOf(want) !== -1) { partial.push(rows[i]); }
		}
		var matches = exact.length ? exact : partial;
		if (matches.length > 1) {
			return { opened: false, reason: 'ambiguous', candidates: matches.map(function (row) { return { name: chatName(row) }; }) };
		}
		if (matches.length === 1) {
			var row = matches[0], target = chatName(row);
			var sameName = currentChat().name.toLowerCase() === target.toLowerCase();
			fireClick(row.querySelector('.ListItem-button') || row.closest('[role="button"]') || row);
			return new Promise(function (resolve) {
				var started = Date.now();
				function check() {
					var chat = currentChat();
					var mounted = isTG() ? !!q('#editable-message-text[contenteditable="true"], .MessageList') : AGENT.chat_open().open || !!q('[data-testid="conversation-panel-messages"]');
					var matched = mounted && chat.name.toLowerCase() === target.toLowerCase();
					var selected = row.isConnected ? chatActive(row, chat.name) : null;
					if (matched && selected !== false && (!sameName || selected === true)) {
						resolve({ opened: true, name: chat.name });
						return;
					}
					if (Date.now() - started >= 2000) {
						resolve({ opened: false, name: target, reason: matched && selected === null ? 'identity_unverified' : 'timed_out' });
						return;
					}
					setTimeout(check, 100);
				}
				check();
			});
		}
		// Preserve the existing two-step search flow for virtualized-away rows.
		var box = searchBox();
		if (box) {
			setBoxText(box, args.name);
			return { opened: false, searched: true, name: args.name };
		}
		return { opened: false, name: args.name, reason: 'not_found' };
	};

	// Prefer one container per bubble in the open conversation, including
	// bubbles without text. Older WhatsApp builds use the fallback hooks.
	function messageRows() {
		if (isTG()) {
			var lists = qa('#MiddleColumn .MessageList');
			for (var t = 0; t < lists.length; t++) {
				if (!lists[t].closest('.Transition_slide-inactive, .Transition_slide-from')) {
					return Array.prototype.slice.call(lists[t].querySelectorAll('.Message'));
				}
			}
			return [];
		}
		var root = q('#main');
		if (!root) { return []; }
		var sels = ['[data-testid^="conv-msg-"]', '.message-in, .message-out', '[data-testid="msg-container"]', '[data-pre-plain-text]'];
		for (var i = 0; i < sels.length; i++) {
			var rows = Array.prototype.slice.call(root.querySelectorAll(sels[i]));
			if (rows.length) {
				return rows.filter(function (row) {
					return !row.parentElement.closest(sels[i]) && !row.closest('[data-testid="quoted-message"]');
				});
			}
		}
		return [];
	}

	function isScrollable(el) {
		if (!el || el.scrollHeight <= el.clientHeight + 20) { return false; }
		var oy = '';
		try { oy = window.getComputedStyle(el).overflowY; } catch (e) {}
		return oy === 'auto' || oy === 'scroll';
	}

	function scrollableWithin(root) {
		if (!root) { return null; }
		if (isScrollable(root)) { return root; }
		var nodes = root.querySelectorAll('div');
		for (var i = 0; i < nodes.length; i++) {
			if (isScrollable(nodes[i])) { return nodes[i]; }
		}
		return null;
	}

	function messageScroller() {
		var found = scrollableWithin(q('[data-testid="conversation-panel-messages"]'));
		if (found) { return found; }
		return scrollableWithin(q('#main'));
	}

	// Direction must come from this bubble, never a shared ancestor.
	function rowOutgoing(el) {
		if (isTG()) { return el.classList.contains('own'); }
		var out = el.classList.contains('message-out'), inn = el.classList.contains('message-in');
		var tails = el.querySelectorAll('[data-icon="tail-out"], [data-icon="tail-in"]');
		for (var i = 0; i < tails.length; i++) {
			if (tails[i].closest('[data-testid="quoted-message"]')) { continue; }
			if (tails[i].getAttribute('data-icon') === 'tail-out') { out = true; } else { inn = true; }
		}
		return out === inn ? null : out;
	}

	function rowMetadata(el) {
		if (el.matches('[data-pre-plain-text]')) { return el.getAttribute('data-pre-plain-text') || ''; }
		var nodes = el.querySelectorAll('[data-pre-plain-text]');
		for (var i = 0; i < nodes.length; i++) {
			if (!nodes[i].closest('[data-testid="quoted-message"]')) { return nodes[i].getAttribute('data-pre-plain-text') || ''; }
		}
		return '';
	}

	// Keep the displayed clock, including AM/PM, without guessing its timezone.
	function rowTime(el) {
		if (isTG()) { return txt(el.querySelector('.message-time')); }
		var m = rowMetadata(el).match(/^\[([^,]+),/);
		if (m) { return m[1].trim(); }
		var meta = el.querySelector('[data-testid="msg-meta"]') || el.querySelector('.meta') || el.querySelector('.time');
		return txt(meta);
	}

	function rowBodies(r) {
		var selector = isTG() ? '.text-content' : '.selectable-text, [data-testid="msg-text"], .text-content';
		return Array.prototype.slice.call(r.querySelectorAll(selector)).filter(function (body) {
			return !body.closest('[data-testid="quoted-message"], .EmbeddedMessage') && !body.parentElement.closest(selector);
		});
	}

	function rowBody(r) {
		return rowBodies(r)[0] || null;
	}

	function bodyText(body) {
		if (!body) { return ''; }
		// Clock/read indicators, quoted previews and reactions are not body text.
		var copy = body.cloneNode(true);
		var controls = copy.querySelectorAll('.MessageMeta, .Reactions, .text-loading, button, [data-testid="msg-meta"], [data-testid="quoted-message"], .EmbeddedMessage');
		for (var i = 0; i < controls.length; i++) { controls[i].remove(); }
		var breaks = copy.querySelectorAll('br');
		for (var j = 0; j < breaks.length; j++) { breaks[j].replaceWith(document.createTextNode('\n')); }
		var images = copy.querySelectorAll('img[alt]');
		for (var k = 0; k < images.length; k++) { images[k].replaceWith(document.createTextNode(images[k].alt)); }
		function content(el) {
			var text = '';
			for (var node = el.firstChild; node; node = node.nextSibling) {
				if (node.nodeType === 3) { text += node.nodeValue; }
				else if (node.nodeType === 1) {
					var block = /^(DIV|P|PRE|BLOCKQUOTE|LI|UL|OL|H[1-6])$/.test(node.tagName);
					if (block && text && !/\n$/.test(text)) { text += '\n'; }
					text += content(node);
					if (block && node.nextSibling && !/\n$/.test(text)) { text += '\n'; }
				}
			}
			return text;
		}
		return content(copy);
	}

	function rowText(r) {
		return rowBodies(r).map(bodyText).join('\n');
	}

	function bodyLinks(bodies) {
		var links = [];
		for (var i = 0; i < bodies.length; i++) {
			var anchors = bodies[i].querySelectorAll('a[href]');
			for (var j = 0; j < anchors.length; j++) {
				var a = anchors[j];
				if (/^https?:/i.test(a.href) && !a.closest('[data-testid="quoted-message"], .EmbeddedMessage, .MessageMeta, .Reactions, .text-loading, button')) {
					links.push({ text: bodyText(a), href: a.href });
				}
			}
		}
		return links;
	}

	function msgSig(r) {
		return (isTG() ? rowText(r) : txt(rowBody(r))) + '\u0001' + rowTime(r);
	}

	function collectMessages(rows, limit) {
		var out = [];
		var start = Math.max(0, rows.length - limit);
		for (var i = start; i < rows.length; i++) {
			var r = rows[i];
			var message = { text: rowText(r), time: rowTime(r), outgoing: rowOutgoing(r) };
			var raw = isTG() ? '' : rowMetadata(r);
			var metadata = raw.match(/^\[([^,]+),\s*([^\]]+)\]\s*(.*):\s*$/);
			if (raw) { message.raw_metadata = raw; }
			if (metadata) { message.date = metadata[2].trim(); message.sender = metadata[3]; }
			var quote = r.querySelector('[data-testid="quoted-message"]');
			if (quote) {
				var quotedBody = quote.querySelector('.selectable-text, [data-testid="msg-text"]');
				message.reply = { sender: txt(quote.querySelector('[data-testid="author"]')), text: bodyText(quotedBody), preview: true };
			}
			var links = bodyLinks(rowBodies(r));
			if (links.length) { message.links = links; }
			out.push(message);
		}
		return out;
	}

	// WhatsApp's bubble data-id is not a chat JID, and window.Store is not
	// reachable. The phone number is only present as visible text. For an unsaved contact the chat
	// title is the raw number; for a saved contact it lives in the Contact
	// info drawer, which we must open, read and close.
	//
	// phoneFromText reduces a rendered number ("+62 812-2681-5608") to digits
	// ("6281226815608"); '' when the text is not a phone number.
	function phoneFromText(t) {
		var m = ('' + (t || '')).match(/\+?\d[\d\s()\-]{7,}/);
		if (!m) { return ''; }
		var d = m[0].replace(/[^0-9]/g, '');
		return d.length >= 8 ? d : '';
	}

	// Read only a recognized group/contact drawer. Its absence is not evidence
	// that this is an individual contact, and member numbers are not its phone.
	function drawerInfo() {
		var drawer = q('[data-testid="chat-info-drawer"]');
		if (!drawer) { return { group: null, phone: '' }; }
		if (drawer.querySelector('[data-testid="group-info-header"]')) { return { group: true, phone: '' }; }
		if (!drawer.querySelector('[data-testid="contact-info-header"]')) { return { group: null, phone: '' }; }
		var els = drawer.querySelectorAll('*');
		for (var i = 0; i < els.length; i++) {
			if (els[i].childElementCount > 0) { continue; }
			var phone = phoneFromText((els[i].textContent || '').trim());
			if (phone) { return { group: false, phone: phone }; }
		}
		return { group: false, phone: '' };
	}

	function currentChat() {
		return { name: txt(chatTitle()), phone: '', is_saved: null, is_group: null };
	}

	// Display names are not unique, so do not cache contact information by name.
	// Poll a drawer we opened without closing one the user already had open.
	function chatWithPhone(cb) {
		var chat = currentChat(), title = chatTitle();
		if (!chat.name || isTG()) { cb(chat); return; }
		var existing = q('[data-testid="chat-info-drawer"]'), owned = null;
		if (!existing) {
			var hdr = q('[data-testid="conversation-info-header"]') || q('#main header');
			var btn = hdr ? (hdr.closest('[role="button"]') || hdr.querySelector('[role="button"]') || hdr) : null;
			if (!btn) { cb(chat); return; }
			try { btn.click(); } catch (e) { cb(chat); return; }
		}
		var started = Date.now();
		function check() {
			if (chatTitle() !== title || currentChat().name !== chat.name) { cb(chat); return; }
			var drawer = q('[data-testid="chat-info-drawer"]');
			if (!existing && !owned && drawer) { owned = drawer; }
			var info = drawerInfo();
			if ((info.group === null || (info.group === false && !info.phone)) && Date.now() - started < 1500) { setTimeout(check, 100); return; }
			if (info.group !== null) {
				chat.is_group = info.group;
				chat.is_saved = info.group || /^\+?[\d\s()\-]+$/.test(chat.name) ? false : null;
				chat.phone = info.phone;
			}
			if (owned && drawer === owned) {
				var closer = owned.querySelector('[aria-label="Close"]');
				if (closer) { try { closer.click(); } catch (e) {} }
			}
			cb(chat);
		}
		check();
	}

	// Read the open conversation. WhatsApp keeps only a window of message rows
	// in the DOM, so when the caller wants more than is rendered we scroll the
	// pane toward the top, accumulating rows until we have enough or run out.
	AGENT.read_messages = function (args) {
		var limit = (args && args.limit) ? args.limit : 50;
		var scroller = messageScroller();
		if (!scroller) {
			return new Promise(function (resolve) {
				var msgs = collectMessages(messageRows(), limit);
				chatWithPhone(function (chat) { resolve({ messages: msgs, chat: chat }); });
			});
		}
		return new Promise(function (resolve) {
			var seen = {};
			var acc = [];
			function snapshot() {
				var rows = messageRows();
				for (var i = rows.length - 1; i >= 0; i--) {
					var r = rows[i];
					var sig = msgSig(r);
					if (!seen[sig]) { seen[sig] = 1; acc.push(r); }
				}
			}
			function finish() {
				try { scroller.scrollTop = scroller.scrollHeight; } catch (e) {}
				acc.reverse();
				var msgs = collectMessages(acc, limit);
				chatWithPhone(function (chat) { resolve({ messages: msgs, chat: chat }); });
			}
			// Bound the loop by wall-clock time, not step count, so a busy page
			// (each setTimeout delayed) can never push us past the RPC timeout.
			// Any throw also resolves instead of hanging the request.
			var started = Date.now();
			function step() {
				try {
					snapshot();
				} catch (e) {
					finish();
					return;
				}
				if (acc.length >= limit || Date.now() - started > 3000) { finish(); return; }
				try { scroller.scrollTop = Math.max(0, scroller.scrollTop - scroller.clientHeight); } catch (e2) {}
				setTimeout(step, 250);
			}
			step();
		});
	};

	// Summarize the open conversation for the reply flow: the last message,
	// whether a reply is warranted (last message is incoming), and the
	// incoming vs outgoing split. The full message list is returned too so
	// the caller has complete context instead of re-reading on its own.
	AGENT.conversation_summary = function (args) {
		var limit = (args && args.limit) ? args.limit : 50;
		var r = AGENT.read_messages({ limit: limit });
		function summarize(msgs, chat) {
			msgs = msgs || [];
			var incoming = 0, outgoing = 0;
			for (var i = 0; i < msgs.length; i++) {
				if (msgs[i].outgoing === true) { outgoing++; } else if (msgs[i].outgoing === false) { incoming++; }
			}
			var last = msgs.length ? msgs[msgs.length - 1] : null;
			return {
				chat: chat || currentChat(),
				total: msgs.length,
				incoming_count: incoming,
				outgoing_count: outgoing,
				last_message: last,
				should_reply: last && last.outgoing === null ? null : !!(last && last.outgoing === false),
				messages: msgs
			};
		}
		if (r && typeof r.then === 'function') {
			return r.then(function (v) { return summarize((v && v.messages) || [], (v && v.chat) || null); });
		}
		return summarize((r && r.messages) || [], (r && r.chat) || null);
	};

	// Give React a tick to register the typed text (and enable the send
	// button) before clicking, then confirm the composer emptied, which is
	// the real signal that the message left.
	AGENT.send_bound_message = function (args) {
		if (mediaBusy) { return { status: 'not_submitted', error: 'another write is in progress' }; }
		var elements = conversationElements(), context = conversationContext();
		var input = elements.input, root = elements.root, header = elements.header;
		if (!context.open || !args || !args.recipient || !args.context_id || context.context_id !== args.context_id || context.name.toLowerCase() !== args.recipient.trim().toLowerCase()) {
			return { status: 'not_submitted', error: 'exact approved conversation could not be verified' };
		}
		var controls = input.closest('footer, .middle-column-footer');
		if (!controls || !root.contains(controls)) { return { status: 'not_submitted', error: 'message controls could not be verified' }; }
		if (!args.text || !composerEmpty(input)) { return { status: 'not_submitted', error: 'text is required and the existing draft must be empty' }; }
		var cancelled = false, clicked = false;
		function cancel(e) { if (e.isTrusted) { cancelled = true; } }
		var events = ['pointerdown', 'keydown', 'paste', 'drop', 'change'];
		function verify() {
			return !cancelled && args.deadline && Date.now() < args.deadline && root.isConnected && header.isConnected && input.isConnected && controls.isConnected && input.closest('footer, .middle-column-footer') === controls && conversationElements().input === input && conversationContext().context_id === context.context_id;
		}
		function finish(error) {
			mediaBusy = false;
			for (var i = 0; i < events.length; i++) { document.removeEventListener(events[i], cancel, true); }
			return { status: clicked ? (error ? 'unknown' : 'submitted') : 'not_submitted', error: error || '' };
		}
		if (!verify()) { return { status: 'not_submitted', error: 'text request expired or conversation changed' }; }
		mediaBusy = true;
		for (var i = 0; i < events.length; i++) { document.addEventListener(events[i], cancel, true); }
		try { setComposer(args.text, input); } catch (e) { return finish('text could not be inserted'); }
		return new Promise(function (resolve) {
			setTimeout(function () {
				if (!verify() || boxText(input, true) !== args.text) { resolve(finish('text or conversation changed before submission')); return; }
				try { clicked = clickSend(input, controls); } catch (e) { clicked = true; resolve(finish('text outcome unknown; inspect the chat before another attempt')); return; }
				setTimeout(function () {
					resolve(finish(clicked && verify() && composerEmpty(input) ? '' : 'text submission was not confirmed'));
				}, 150);
			}, 150);
		});
	};

	AGENT.send_message = function (args) {
		if (!args || !args.text) { throw new Error('text required'); }
		setComposer(args.text);
		return new Promise(function (resolve) {
			setTimeout(function () {
				var clicked = clickSend();
				setTimeout(function () {
					var box = composer();
					var left = box ? boxText(box) : '';
					resolve({ sent: clicked && left === '', remaining: left });
				}, 150);
			}, 150);
		});
	};

	AGENT.composer_set = function (args) {
		return { ok: setComposer((args && args.text) || '') };
	};

	AGENT.composer_ready = function () {
		return { ready: !!composer() };
	};

	// chat_open reports whether a real conversation panel is mounted.
	// composer() alone is a false positive on the home screen: its loose
	// selectors also match the search box (div[contenteditable][role=textbox]),
	// which made the send flow race the SPA navigation and time out.
	AGENT.chat_open = function () {
		var strong = !!q('[data-testid="conversation-compose-box-input"]');
		var footerBox = !!q('footer div[contenteditable="true"]');
		return { open: strong || footerBox, strong: strong, footer: footerBox, href: location.href };
	};

	AGENT.page_state = function () {
		return { href: location.href, title: document.title, ready: !!composer() };
	};

	// open_chat_phone opens a chat by phone number WITHOUT any navigation:
	// it types the digits into the chat-list search box and clicks the first
	// result row (for a phone-number search the direct conversation is always
	// the top hit). The old deep-link approach (location.assign to
	// /send?phone=) forces a full SPA reload and bounces back to home when
	// the store is not ready, which the user sees as endless reloading.
	// Note: rows show the contact NAME, never the number, so matching digits
	// against row text cannot work — clicking the first row is the reliable
	// signal.
	AGENT.open_chat_phone = function (args) {
		var phone = ((args && args.phone) || '').replace(/[^0-9]/g, '');
		if (!phone) { return { navigated: false }; }
		function isOpen() {
			return !!q('[data-testid="conversation-compose-box-input"]') || !!q('footer div[contenteditable="true"]');
		}
		function rows() {
			return all([
				'[data-testid="cell-frame-container"]',
				'#pane-side [role="listitem"]',
				'.chat-list .ListItem',
				'a.chat-item'
			]);
		}
		function clickRow(row) {
			fireClick(row.closest && row.closest('[role="button"]') ? row.closest('[role="button"]') : row);
		}
		return new Promise(function (resolve) {
			function done(opened, via) {
				try {
					var box = searchBox();
					if (box && boxText(box)) { setBoxText(box, ''); }
				} catch (e) {}
				resolve({ navigated: opened, opened: opened, via: via, phone: phone });
			}
			var box = searchBox();
			if (!box) { resolve({ navigated: false, reason: 'no-search-box', phone: phone }); return; }
			setBoxText(box, phone);
			setTimeout(function () {
				var list = rows();
				if (!list.length) { done(false, 'search-no-results'); return; }
				clickRow(list[0]);
				setTimeout(function () { done(isOpen(), 'search-first'); }, 1200);
			}, 1800);
		});
	};

	// media_debug dumps live DOM state for diagnosing stuck media previews.
	// args.clickAttach opens the attach (plus) menu and dumps the menu items.
	// args.clickItem="<text>" also clicks a matching menu item (with the file
	// input's own click() suppressed so no OS dialog opens) and reports which
	// input accept string that item tried to open, plus any showOpenFilePicker
	// calls (the File System Access API path modern WhatsApp Web may use).
	AGENT.media_debug = function (args) {
		function inputsDump() {
			var out = [];
			try {
				var els = document.querySelectorAll('input[type="file"]');
				for (var i = 0; i < els.length; i++) {
					var par = els[i].closest('[role="menuitem"],[role="button"],button,[data-testid]');
					out.push({
						accept: els[i].getAttribute('accept') || '',
						multiple: !!els[i].multiple,
						files: (els[i].files ? els[i].files.length : 0),
						par: par ? ((par.getAttribute('aria-label') || '') + '|' + (par.getAttribute('data-testid') || '')) : ''
					});
				}
			} catch (e0) {}
			return out;
		}
		function footerDump() {
			var out = [];
			try {
				var btns = document.querySelectorAll('footer [role="button"],footer button');
				for (var i = 0; i < btns.length && out.length < 30; i++) {
					var ic = '';
					try { var sp = btns[i].querySelector('span[data-icon]'); if (sp) { ic = sp.getAttribute('data-icon') || ''; } } catch (e1) {}
					out.push({ aria: (btns[i].getAttribute('aria-label') || ''), tid: (btns[i].getAttribute('data-testid') || ''), icon: ic });
				}
			} catch (e2) {}
			return out;
		}
		function menuDump() {
			var out = [];
			try {
				var items = document.querySelectorAll('[role="menuitem"],[role="menu"] *,[data-testid^="mi-"]');
				for (var i = 0; i < items.length && out.length < 40; i++) {
					var t = (items[i].textContent || '').trim();
					var al = items[i].getAttribute('aria-label') || '';
					if (!t && !al) { continue; }
					out.push({ tid: (items[i].getAttribute('data-testid') || ''), aria: al, text: t.slice(0, 40) });
				}
				// Attach-menu items may be plain div[role=button]/li rather than
				// role=menuitem, so also scan those outside the footer.
				var btns = document.querySelectorAll('div[role="button"],li');
				for (var b = 0; b < btns.length && out.length < 60; b++) {
					if (btns[b].closest && btns[b].closest('footer')) { continue; }
					var bt = (btns[b].textContent || '').trim();
					var ba = btns[b].getAttribute('aria-label') || '';
					if (!ba && (!bt || bt.length > 40)) { continue; }
					out.push({ tid: (btns[b].getAttribute('data-testid') || ''), aria: ba, text: bt.slice(0, 40) });
				}
			} catch (e3) {}
			return out;
		}
		function base() {
			var comp = composer();
			return { href: location.href, title: document.title, inputs: inputsDump(), footer: footerDump(), menu: menuDump(), composer: comp ? txt(comp) : '' };
		}
		function findAttach() {
			var btns = document.querySelectorAll('footer [role="button"],footer button');
			for (var i = 0; i < btns.length; i++) {
				var ic = '', al = (btns[i].getAttribute('aria-label') || '').toLowerCase();
				try { var sp = btns[i].querySelector('span[data-icon]'); if (sp) { ic = sp.getAttribute('data-icon') || ''; } } catch (e) {}
				if (ic === 'plus' || ic === 'plus-rounded' || al.indexOf('attach') !== -1 || al.indexOf('lampirkan') !== -1) { return btns[i]; }
			}
			return null;
		}
		if (!(args && args.clickAttach)) { return base(); }
		var btn = findAttach();
		var clickedAttach = false, clickMethod = '';
		if (btn) { try { btn.click(); clickedAttach = true; clickMethod = 'native'; } catch (e4) {} }
		var want = (args && args.clickItem) || '';
		if (want) {
			// Suppress the input's own click() so probing a menu item never
			// opens a native OS file dialog, and record what it tried to open.
			window.__dbgOrigInputClick = HTMLInputElement.prototype.click;
			window.__dbgInputClicks = [];
			HTMLInputElement.prototype.click = function () {
				if (this.type === 'file') { window.__dbgInputClicks.push(this.getAttribute('accept') || ''); return; }
				return window.__dbgOrigInputClick.apply(this, arguments);
			};
			window.__dbgOrigPicker = window.showOpenFilePicker;
			window.__dbgPickerCalls = 0;
			try { window.showOpenFilePicker = function () { window.__dbgPickerCalls++; return Promise.reject(new Error('blocked')); }; } catch (e5) {}
		}
		return new Promise(function (resolve) {
			function finish(afterMenu, method, itemClicked) {
				var want2 = (args && args.clickItem) || '';
				if (!want2) { resolve({ clickedAttach: clickedAttach, clickMethod: method, afterMenu: afterMenu }); return; }
				var itemHit = itemClicked || '';
				var items = document.querySelectorAll('[role="menuitem"],[role="menu"] *,[data-testid^="mi-"],div[role="button"],li');
				for (var j = 0; j < items.length; j++) {
					if (items[j].closest && items[j].closest('footer')) { continue; }
					var t = (items[j].textContent || '').toLowerCase();
					var a = (items[j].getAttribute('aria-label') || '').toLowerCase();
					if (t.indexOf(String(want2).toLowerCase()) !== -1 || a.indexOf(String(want2).toLowerCase()) !== -1) { try { fireClick(items[j]); itemHit = (items[j].textContent || items[j].getAttribute('aria-label') || '').trim().slice(0, 40); } catch (e6) {} break; }
				}
				setTimeout(function () {
					var res = { clickedAttach: clickedAttach, clickMethod: method, clickItem: want2, itemClicked: itemHit, inputClickHits: window.__dbgInputClicks || [], pickerCalls: window.__dbgPickerCalls || 0, afterMenu: afterMenu, afterItem: base() };
					try { HTMLInputElement.prototype.click = window.__dbgOrigInputClick; } catch (e7) {}
					try { window.showOpenFilePicker = window.__dbgOrigPicker; } catch (e8) {}
					resolve(res);
				}, 1000);
			}
			setTimeout(function () {
				var afterMenu = base();
				// If the native click did not open a menu, try the full pointer
				// sequence before giving up.
				if (afterMenu.menu.length === 0 && btn) {
					try { fireClick(btn); } catch (e9) {}
					setTimeout(function () { finish(base(), 'native+fire', ''); }, 1200);
					return;
				}
				finish(afterMenu, clickMethod, '');
			}, 1200);
		});
	};

	var mediaBusy = false;
	AGENT.send_attachment = function (args) {
		if (mediaBusy) { return { status: 'not_submitted', error: 'another attachment is in progress' }; }
		var elements = conversationElements(), root = elements.root, header = elements.header, input = elements.input;
		var context = conversationContext();
		var href = location.href;
		var recipient = args && args.recipient;
		if ((!isWA() && !isTG()) || !root || !header || !input || !recipient || txt(header).toLowerCase() !== recipient.trim().toLowerCase()) {
			return { status: 'not_submitted', error: 'exact open recipient could not be verified' };
		}
		if (!context.open || (args.context_id && args.context_id !== context.context_id)) { return { status: 'not_submitted', error: 'conversation context changed after approval' }; }
		if (!input.isContentEditable && input.getAttribute('contenteditable') !== 'true') { return { status: 'not_submitted', error: 'conversation composer is not editable' }; }
		if (!composerEmpty(input) || attachmentPreview()) {
			return { status: 'not_submitted', error: 'finish the existing draft or attachment first' };
		}
		if (!args.deadline || !isFinite(args.deadline) || Date.now() >= args.deadline) {
			return { status: 'not_submitted', error: 'attachment request expired' };
		}
		var cancelled = false;
		function cancel(e) { if (e.isTrusted) { cancelled = true; } }
		var events = ['pointerdown', 'keydown', 'paste', 'drop', 'change'];
		for (var i = 0; i < events.length; i++) { document.addEventListener(events[i], cancel, true); }
		function verify() {
			return !cancelled && conversationContext(true).context_id === context.context_id && Date.now() < args.deadline && location.href === href && root.isConnected && header.isConnected && txt(header).toLowerCase() === recipient.trim().toLowerCase();
		}
		function finish(value) {
			for (var i = 0; i < events.length; i++) { document.removeEventListener(events[i], cancel, true); }
			return { status: value.sent === true ? 'submitted' : value.clicked ? 'unknown' : 'not_submitted', file: args.filename, as: args.as, error: value.error || (value.stuck ? 'attachment preview did not finish' : '') };
		}
		try {
			return Promise.resolve(AGENT.send_media({ data: args.data, filename: args.filename, mime: args.mime, caption: args.caption, as: args.as, verify: verify, humanizer: { base: 0, jitter: 0, typing: 0, send: 0 } })).then(finish, function () { return finish({ clicked: true, error: 'attachment outcome unknown; check the chat before a new attempt' }); });
		} catch (e) { return finish({ clicked: true, error: 'attachment outcome unknown; check the chat before a new attempt' }); }
	};

	// send_media attaches one file (base64) to the open chat and sends it,
	// with an optional text caption. Three modes:
	//   sticker  - WhatsApp keeps a persistent input[accept="image/*"] in the
	//              compose area; injecting an image there produces a sticker.
	//   media    - open the attach menu and choose "Photos & videos".
	//   document - open the attach menu and choose "Document".
	// The menu items are div[role=button] with an aria-label. Choosing one makes
	// WhatsApp open its own file input for that kind; we intercept the input's
	// click() (or showOpenFilePicker) and hand it our File instead of the OS
	// dialog, so the resulting message type matches the menu choice. Returns a
	// Promise; the Go bridge unwraps it.
	AGENT.send_media = function (args) {
		if (mediaBusy) { return { sent: false, error: 'another attachment is in progress' }; }
		mediaBusy = true;
		function done(value) { mediaBusy = false; return value; }
		try {
			return Promise.resolve(sendMedia(args)).then(done, function (error) { mediaBusy = false; throw error; });
		} catch (e) { mediaBusy = false; throw e; }
	};

	function sendMedia(args) {
		var verify = args && args.verify;
		var b64 = (args && args.data) || '';
		var name = (args && args.filename) || 'upload.bin';
		var mime = (args && args.mime) || 'application/octet-stream';
		var caption = (args && args.caption) || '';
		var asMode = ((args && args.as) || '').toLowerCase();
		if (!b64) { return { sent: false, error: 'data required' }; }
		var bin;
		try { bin = atob(b64); } catch (e) { return { sent: false, error: 'bad base64' }; }
		var bytes = new Uint8Array(bin.length);
		for (var i = 0; i < bin.length; i++) { bytes[i] = bin.charCodeAt(i); }
		var file;
		try { file = new File([bytes], name, { type: mime }); }
		catch (e) { return { sent: false, error: 'file ctor: ' + e }; }

		var wantSticker = asMode === 'sticker';
		var wantDoc = asMode === 'document' || asMode === 'file' || (asMode === '' && mime.indexOf('image/') !== 0);
		// Humanizer. Each stage waits a configurable time, and every wait is
		// jittered so the sequence of clicks does not look like a bot on a
		// metronome. Callers tune it per request via args.humanizer:
		//   base   - default for every stage below (ms)
		//   jitter - random fraction added to each wait, 0..1
		//   open   - pause before opening the attach menu (ms)
		//   item   - pause before clicking the menu item, and between retries (ms)
		//   send   - pause after the preview mounts, before clicking send (ms)
		//   typing - per-character delay while typing the caption (ms, 0 = instant)
		// args.delay is kept as a backward-compatible alias for base.
		var hum = (args && args.humanizer) || {};
		function hnum(v, d) { var n = parseInt(v, 10); return (isFinite(n) && n >= 0) ? n : d; }
		var humBase = hnum((args && args.delay), hnum(hum.base, 1500));
		var humJit = (hum.jitter === undefined || hum.jitter === null) ? 0.6 : Math.min(1, Math.max(0, parseFloat(hum.jitter) || 0));
		var openMs = hnum(hum.open, humBase);
		var itemMs = hnum(hum.item, humBase);
		var sendMs = hnum(hum.send, humBase);
		var typingMs = hnum(hum.typing, 0);
		function jit(ms) { return ms > 0 ? ms + Math.floor(Math.random() * Math.ceil(ms * humJit)) : 0; }

		function injectInto(input) {
			if (verify && !verify()) { throw new Error('attachment cancelled'); }
			var dt = new DataTransfer();
			dt.items.add(file);
			input.files = dt.files;
			input.dispatchEvent(new Event('change', { bubbles: true }));
		}
		function attachBtn() {
			if (isTG()) { return q('#MiddleColumn .AttachMenu--button'); }
			var btns = document.querySelectorAll('footer [role="button"],footer button');
			for (var i = 0; i < btns.length; i++) {
				var ic = '', al = (btns[i].getAttribute('aria-label') || '').toLowerCase();
				try { var sp = btns[i].querySelector('span[data-icon]'); if (sp) { ic = sp.getAttribute('data-icon') || ''; } } catch (e) {}
				if (ic === 'ic-attach-file' || al === 'attach' || al.indexOf('lampirkan') !== -1) { return btns[i]; }
			}
			return null;
		}
		function menuItem(label) {
			if (isTG()) {
				var marked = q('.AttachMenu [data-testid="attach-' + (wantDoc ? 'document' : 'media') + '"]');
				var icon = q('.AttachMenu .MenuItem .icon-' + (wantDoc ? 'document' : 'media'));
				return marked || (icon && icon.closest('.MenuItem'));
			}
			// Match only the attach-menu items, by their aria-label (the DOM
			// probe confirmed they carry aria-label "Document" / "Photos &
			// videos"). A textContent fallback matched document message bubbles
			// already in the chat, so the menu never opened and the send stuck.
			var els = document.querySelectorAll('div[role="button"],li,[role="menuitem"]');
			var want = label.toLowerCase();
			for (var j = 0; j < els.length; j++) {
				if (els[j].closest && els[j].closest('footer')) { continue; }
				var al = (els[j].getAttribute('aria-label') || '').toLowerCase();
				if (al === want || al.indexOf(want) === 0) { return els[j]; }
			}
			return null;
		}
		function stickerInput() {
			var els = document.querySelectorAll('input[type="file"]');
			for (var i = 0; i < els.length; i++) {
				var acc = (els[i].getAttribute('accept') || '').toLowerCase();
				if (acc.indexOf('image') !== -1 && acc.indexOf('video') === -1) { return els[i]; }
			}
			return els.length ? els[0] : null;
		}
		// typeCaption types the caption one character at a time with a human
		// per-key delay, then calls done. With typing off it inserts the whole
		// string in one go.
		function typeCaption(box, text, done) {
			var i = 0;
			(function step() {
				if (i >= text.length) { done(); return; }
				try { document.execCommand('insertText', false, text.charAt(i)); } catch (e) {}
				i++;
				setTimeout(step, typingMs + Math.floor(Math.random() * Math.ceil(typingMs * 0.5)));
			})();
		}
		function attachmentSendButton() {
			if (isTG()) {
				var marked = q('[data-testid="attachment-send"]');
				var captionBox = q('#editable-message-text-modal');
				var modal = captionBox && captionBox.closest('.Modal[role="dialog"]');
				return marked || (modal && modal.querySelector('button .icon-new-send'));
			}
			return first([
				'button[aria-label="Send 1 selected"]',
				'[role="button"][aria-label="Send 1 selected"]',
				'span[data-icon="wds-ic-send-filled"]'
			]);
		}
		// pollSend waits for WhatsApp's media/document preview, inserts the
		// caption once the caption box mounts, waits a human pause after the
		// send button appears, clicks it, and resolves when the preview closes.
		function pollSend(resolve, via) {
			var tries = 0, clicked = false, btnSel = '', capDone = false, capBusy = false, seenAt = 0;
			// One jittered send pause for this call, applied once the send
			// button is on screen (so a big upload is not clicked too early).
			var sendDelay = jit(sendMs);
			// The poll window must outlast the send pause and any caption typing
			// without hitting the RPC timeout.
			var maxTries = 60 + Math.ceil((sendDelay + typingMs * caption.length) / 500);
			var timer = setInterval(function () {
				tries++;
				if (verify && !verify()) {
					clearInterval(timer);
					resolve({ sent: false, clicked: clicked, error: 'attachment cancelled: conversation, user interaction or deadline changed' });
					return;
				}
				if (caption && !capDone && !capBusy) {
					var capBox = first(['[data-testid="caption-input"]', '#editable-message-text-modal', 'div[aria-label="Add a caption"]', '[data-testid="media-caption-input"]', 'div[role="textbox"][aria-label*="caption"]']);
					if (capBox && (!verify || ((capBox.isContentEditable || capBox.getAttribute('contenteditable') === 'true') && capBox.getAttribute('aria-disabled') !== 'true'))) {
						capBusy = true;
						try {
							capBox.focus();
							try { document.execCommand('selectAll', false, null); } catch (eCap1) {}
							if (typingMs > 0) {
								typeCaption(capBox, caption, function () { capBusy = false; capDone = true; });
							} else {
								document.execCommand('insertText', false, caption);
								capBusy = false; capDone = !verify || boxText(capBox, true) === caption;
							}
						} catch (eCap) { capBusy = false; capDone = !verify; }
						// Let the page commit caption state before a later poll can send.
						return;
					}
				}
				var btn = verify ? attachmentSendButton() : attachmentSendButton() || first([
					'[data-testid="send"]',
					'div[role="button"][aria-label="Send"]',
					'button[aria-label="Send"]',
					'button[aria-label="Kirim"]',
					'span[data-icon="wds-ic-send-filled"]',
					'span[data-icon="send"]'
				]);
				if (btn) {
					if (!seenAt) { seenAt = Date.now(); }
					// Do not send mid-typing, and let the preview settle first.
					if (!capBusy && !clicked && !btn.disabled && Date.now() - seenAt >= sendDelay) {
						if (verify) {
							var captionBox = isTG() ? first(['[data-testid="caption-input"]', '#editable-message-text-modal']) : first(['div[aria-label="Add a caption"]', '[data-testid="media-caption-input"]', 'div[role="textbox"][aria-label*="caption"]']);
							var captionText = captionBox ? boxText(captionBox, true) : '';
							// Empty contenteditable placeholders can contribute line breaks to innerText.
							if (caption === '' && captionBox && !captionBox.textContent && /^[\r\n]*$/.test(captionText)) { captionText = ''; }
							var control = btn.closest('button, [role="button"]') || btn;
							if (!captionBox || !(captionBox.isContentEditable || captionBox.getAttribute('contenteditable') === 'true') || captionBox.getAttribute('aria-disabled') === 'true' || captionText !== caption || control.disabled || control.getAttribute('aria-disabled') === 'true' || !verify()) { return; }
						}
						var sels = ['[data-testid="send"]', 'div[role="button"][aria-label="Send"]', 'button[aria-label="Send"]', 'button[aria-label="Kirim"]', 'span[data-icon="wds-ic-send-filled"]', 'span[data-icon="send"]'];
						for (var si = 0; si < sels.length; si++) { try { if (document.querySelector(sels[si])) { btnSel = sels[si]; break; } } catch (eSi) {} }
						var el = btn.closest ? (btn.closest('[role="button"],button') || btn) : btn;
						try { fireClick(el); } catch (e3) {}
						clicked = true;
					}
				}
				// The media-preview marker alone is not proof of completion (it
				// is usually absent from the DOM), so also require the media
				// send button to be gone.
				var panelGone = verify ? !attachmentSendButton() && !q('[data-testid="media-preview"], [data-testid="preview"]') : !attachmentSendButton() && !first([
					'[data-testid="media-preview"]',
					'[data-testid="preview"]',
					'div[role="button"][aria-label="Send"]',
					'span[data-icon="wds-ic-send-filled"]'
				]);
				if (clicked && panelGone && tries > 2) {
					clearInterval(timer);
					resolve({ sent: true, file: name, as: asMode, via: via });
				}
				if (tries > maxTries) {
					clearInterval(timer);
					resolve({ sent: false, file: name, stuck: true, clicked: clicked, btnSel: btnSel, as: asMode, via: via, tries: tries, dbg: { href: location.href, title: document.title } });
				}
			}, 500);
		}

		if (wantSticker) {
			var sIn = stickerInput();
			if (!sIn) { return { sent: false, error: 'sticker input not found' }; }
			try { injectInto(sIn); } catch (e) { return { sent: false, error: 'inject: ' + e }; }
			return new Promise(function (resolve) { pollSend(resolve, 'sticker:direct'); });
		}

		// media / document: open the attach menu and choose the matching item.
		var label = wantDoc ? 'document' : 'photos';
		var ab = attachBtn();
		if (!ab) { return { sent: false, error: 'attach button not found' }; }
		var origClick = HTMLInputElement.prototype.click;
		var origPicker = window.showOpenFilePicker;
		var injected = false, hits = [];
		HTMLInputElement.prototype.click = function () {
			if (this.type === 'file') {
				hits.push(this.getAttribute('accept') || '');
				if (!injected) { injected = true; try { injectInto(this); } catch (e) {} }
				return;
			}
			return origClick.apply(this, arguments);
		};
		try { window.showOpenFilePicker = function () { return Promise.resolve([{ getFile: function () { if (verify && !verify()) { return Promise.reject(new Error('attachment cancelled')); } injected = true; return Promise.resolve(file); } }]); }; } catch (eP) {}
		return new Promise(function (resolve) {
			var waited = 0, opened = false;
			function tryItem() {
				if (verify && !verify()) {
					HTMLInputElement.prototype.click = origClick;
					try { window.showOpenFilePicker = origPicker; } catch (eCancel) {}
					resolve({ sent: false, error: 'attachment cancelled' });
					return;
				}
				var item = menuItem(label);
				// Human pause first, then open the menu only when the item is
				// not already on screen (a second attach click would close it).
				if (!item && !opened) {
					opened = true;
					try { if (isTG()) { fireClick(ab); } else { ab.click(); } } catch (eA) {}
					setTimeout(tryItem, verify ? 100 : jit(itemMs));
					return;
				}
				// Wait for the menu to mount before clicking: a click on a
				// not-yet-rendered item silently falls through to the sticker
				// input, which sends a document as a sticker.
				if (!item && (verify ? verify() : waited < 8)) { waited++; setTimeout(tryItem, verify ? 100 : jit(itemMs)); return; }
				var itemHit = item ? (item.getAttribute('aria-label') || item.textContent || '').trim().slice(0, 40) : '';
				if (item) { try { fireClick(item); } catch (eI) {} }
				function afterPick() {
					if (verify && !injected && verify()) { setTimeout(afterPick, 100); return; }
					try { HTMLInputElement.prototype.click = origClick; } catch (eR1) {}
					try { window.showOpenFilePicker = origPicker; } catch (eR2) {}
					if (verify && !injected) { resolve({ sent: false, error: 'file input did not accept the attachment' }); return; }
					if (!injected) {
						// The item may not have called input.click(); fall back to
						// injecting into the input whose accept matches the kind.
						// A document input accepts "*" (all files) or an
						// application/* type; the sticker input's "image/*" must
						// not match, or a document would be sent as a sticker.
						var els = document.querySelectorAll('input[type="file"]');
						for (var m = 0; m < els.length; m++) {
							var a2 = (els[m].getAttribute('accept') || '').toLowerCase();
							var isDocA = a2 === '*' || a2.indexOf('*/*') !== -1 || a2.indexOf('application/') !== -1;
							if (wantDoc ? isDocA : (a2.indexOf('image') !== -1 && a2.indexOf('video') !== -1)) {
								try { injectInto(els[m]); injected = true; } catch (eF) {}
								break;
							}
						}
					}
					pollSend(resolve, (wantDoc ? 'document' : 'media') + ':menu=' + itemHit + ' hits=' + hits.join(',') + ' injected=' + injected + ' waited=' + waited);
				}
				setTimeout(afterPick, verify ? 100 : jit(itemMs));
			}
			setTimeout(tryItem, jit(openMs));
		});
	}

	AGENT.export_chat = function (args) {
		return AGENT.read_messages(args);
	};

	// Quick replies: a /token that exactly matches a saved shortcut is swapped
	// for its text as the user types. The map is pushed from Go.
	var quickReplies = {};

	document.addEventListener('input', function (ev) {
		var box = composer();
		if (!box || ev.target !== box) { return; }
		var t = (box.innerText || box.textContent || '').trim();
		if (!t || t.charAt(0) !== '/') { return; }
		var repl = quickReplies[t];
		if (typeof repl === 'string' && repl) { setComposer(repl); }
	}, true);

	window.wagramAgent = {
		setQuickReplies: function (json) {
			try { quickReplies = JSON.parse(json) || {}; } catch (e) { quickReplies = {}; }
		},
		readMessages: function (limit) {
			try {
				var r = AGENT.read_messages({ limit: limit });
				if (r && typeof r.then === 'function') {
					return r.then(function (v) { return JSON.stringify(v); },
						function () { return '{"messages":[]}'; });
				}
				return Promise.resolve(JSON.stringify(r));
			} catch (e) { return Promise.resolve('{"messages":[]}'); }
		},
		setComposer: function (text) {
			try { setComposer(text); return true; } catch (e) { return false; }
		},
		call: function (id, fn, argsJson) {
			function reply(result) {
				try { window.wagramAgentReply(id, JSON.stringify(result)); } catch (e2) {}
			}
			try {
				var f = AGENT[fn];
				if (typeof f !== 'function') { throw new Error('unknown agent fn: ' + fn); }
				var args = argsJson ? JSON.parse(argsJson) : {};
				var r = f(args);
				if (r && typeof r.then === 'function') {
					r.then(function (v) { reply({ ok: true, value: v }); },
						function (e) { reply({ ok: false, error: String((e && e.message) || e) }); });
				} else {
					reply({ ok: true, value: r });
				}
			} catch (e) {
				reply({ ok: false, error: String((e && e.message) || e) });
			}
		}
	};

	// Pull the saved shortcuts once the page is alive. Doing it here rather
	// than from Go avoids racing the document load.
	try {
		if (typeof window.wagramQuickRepliesState === 'function') {
			window.wagramQuickRepliesState().then(function (list) {
				var m = {};
				for (var i = 0; i < (list || []).length; i++) { m[list[i].token] = list[i].text; }
				window.wagramAgent.setQuickReplies(JSON.stringify(m));
			});
		}
	} catch (e3) {}
})();
`
