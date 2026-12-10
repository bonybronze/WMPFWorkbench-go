package core

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"wmpfworkbench/internal/cdp"
)

func buildInspectActiveUIJS(frameName string, refGen, maxEls int, includeHidden bool) string {
	return fmt.Sprintf(`(() => {
  const wantName = %s;
  const refGen = %d;
  const maxEls = %d;
  const includeHidden = %t;

  let pf = wantName ? document.querySelector('iframe[name="' + wantName + '"]') : null;
  if (!pf) {
    const appFrame = document.querySelector('iframe[name=appContext]');
    const aw = (appFrame && appFrame.contentWindow) || window;
    const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
    const top = pages.length ? pages[pages.length - 1] : null;
    const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
    if (wid > 0) pf = document.querySelector('iframe[name="page-frame_' + wid + '"]');
  }
  if (!pf) {
    const candidates = Array.from(document.querySelectorAll('iframe.page_frame'));
    for (const c of candidates) {
      try {
        if (c.contentDocument && c.contentDocument.body && c.contentDocument.body.innerHTML.length > 200) {
          pf = c; break;
        }
      } catch (e) {}
    }
  }
  if (!pf || !pf.contentDocument || !pf.contentDocument.body) {
    return { ok: false, error: 'active page-frame iframe not accessible' };
  }
  const d = pf.contentDocument;
  const w = pf.contentWindow;
  const fr = pf.getBoundingClientRect();
  const vw = w.innerWidth || fr.width || 414;
  const vh = w.innerHeight || fr.height || 736;

  const interactiveTags = new Set([
    'wx-button', 'button', 'wx-input', 'input', 'wx-textarea', 'textarea',
    'wx-navigator', 'a', 'wx-picker', 'wx-switch', 'wx-checkbox', 'wx-radio', 'wx-slider'
  ]);

  const roleOf = el => {
    const tag = el.tagName.toLowerCase();
    if (tag === 'wx-input' || tag === 'input' || tag === 'wx-textarea' || tag === 'textarea') return 'input';
    if (tag === 'wx-button' || tag === 'button') return 'button';
    if (tag === 'wx-navigator' || tag === 'a') return 'link';
    if (tag === 'wx-switch' || tag === 'wx-checkbox' || tag === 'wx-radio') return 'toggle';
    if (tag === 'wx-picker' || tag === 'wx-slider') return 'picker';
    return 'clickable';
  };

  const isInteractive = (el, style) => {
    const tag = el.tagName.toLowerCase();
    if (interactiveTags.has(tag)) return true;
    if (el.getAttribute('role') === 'button' || el.getAttribute('role') === 'tab' || el.getAttribute('role') === 'link') return true;
    if (el.hasAttribute('data-event-opts') || el.hasAttribute('open-type')) return true;
    if (style && style.cursor === 'pointer') {
      const txt = (el.innerText || '').trim();
      if (txt.length > 0 && txt.length <= 80) return true;
    }
    if ((tag === 'wx-view' || tag === 'wx-text') && el.children.length === 0) {
      const txt = (el.textContent || '').trim();
      if (txt.length >= 1 && txt.length <= 40) {
        const p = el.parentElement;
        if (p && (p.hasAttribute('data-event-opts') || p.getAttribute('role') === 'button' || (w.getComputedStyle(p).cursor === 'pointer'))) {
          return false; // parent will be captured
        }
      }
    }
    return false;
  };

  const results = [];
  const resultNodes = [];
  const seenRects = new Set();
  const walk = root => {
    if (!root) return;
    const nodes = root.querySelectorAll ? root.querySelectorAll('*') : [];
    for (const el of nodes) {
      if (el.shadowRoot) walk(el.shadowRoot);
      let style;
      try { style = w.getComputedStyle(el); } catch (e) { continue; }
      if (!isInteractive(el, style)) continue;
      if (!includeHidden) {
        if (style.display === 'none' || style.visibility === 'hidden' || parseFloat(style.opacity || '1') <= 0.02) continue;
      }
      const r = el.getBoundingClientRect();
      if (r.width < 6 || r.height < 6) continue;
      const inVP = r.bottom > 0 && r.top < vh && r.right > 0 && r.left < vw;
      if (!includeHidden && !inVP) continue;

      const cx = r.left + r.width / 2;
      const cy = r.top + r.height / 2;
      if (!includeHidden && cx >= 0 && cy >= 0 && cx < vw && cy < vh) {
        try {
          const hit = d.elementFromPoint(cx, cy);
          if (hit && hit !== el && !el.contains(hit) && !hit.contains(el)) {
            continue; // occluded by overlay/modal
          }
        } catch (e) {}
      }

      const key = Math.round(r.left/4) + ':' + Math.round(r.top/4) + ':' + Math.round(r.width/4) + ':' + Math.round(r.height/4);
      if (seenRects.has(key)) continue;
      seenRects.add(key);

      const tag = el.tagName.toLowerCase();
      const rawText = (el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim();
      const text = rawText.length > 60 ? rawText.slice(0, 60) + '...' : rawText;
      let val = '';
      if ('value' in el && typeof el.value === 'string') val = el.value.slice(0, 60);
      else if (el.getAttribute('value')) val = String(el.getAttribute('value')).slice(0, 60);
      const placeholder = el.getAttribute('placeholder') || '';
      const openType = el.getAttribute('open-type') || '';
      let hint = '';
      if (openType) hint = 'native:' + openType;
      else if (el.hasAttribute('data-event-opts')) hint = '__e';
      else if (el.getAttribute('id')) hint = '#' + el.getAttribute('id');

      results.push({
        tag: tag,
        role: roleOf(el),
        text: text,
        value: val,
        placeholder: placeholder,
        open_type: openType,
        event_hint: hint,
        disabled: !!(el.disabled || el.hasAttribute('disabled')),
        in_viewport: inVP,
        rect: { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) }
      });
      resultNodes.push(el);
    }
  };
  walk(d.body);

  // Fallback: if strict interactive heuristics found very few nodes, also include short leaf wx-view/wx-text elements
  if (results.length < 3) {
    const fallbackNodes = d.body.querySelectorAll('wx-view, wx-text, wx-image');
    for (const el of fallbackNodes) {
      if (results.length >= maxEls) break;
      const r = el.getBoundingClientRect();
      if (r.width < 20 || r.height < 16 || r.width > vw * 0.98 && r.height > vh * 0.7) continue;
      const inVP = r.bottom > 0 && r.top < vh && r.right > 0 && r.left < vw;
      if (!inVP) continue;
      const txt = (el.innerText || '').replace(/\s+/g, ' ').trim();
      if (!txt || txt.length > 40) continue;
      const key = Math.round(r.left/4) + ':' + Math.round(r.top/4) + ':' + Math.round(r.width/4) + ':' + Math.round(r.height/4);
      if (seenRects.has(key)) continue;
      seenRects.add(key);
      results.push({
        tag: el.tagName.toLowerCase(),
        role: 'text',
        text: txt,
        value: '',
        placeholder: '',
        open_type: '',
        event_hint: '',
        disabled: false,
        in_viewport: true,
        rect: { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) }
      });
      resultNodes.push(el);
    }
  }

  // Bind live DOM nodes to @e1..@eN in page-frame window so subsequent tap/input
  // resolves live coordinates even if async ads or dynamic content shift layout.
  const slicedNodes = resultNodes.slice(0, maxEls);
  const refMap = {};
  for (let i = 0; i < slicedNodes.length; i++) {
    refMap['@e' + (i + 1)] = slicedNodes[i];
  }
  w.__wmpfRefNodes = { gen: refGen, map: refMap };

  return {
    ok: true,
    frame_name: pf.name || '',
    frame_rect: { x: Math.round(fr.left), y: Math.round(fr.top), w: Math.round(fr.width), h: Math.round(fr.height) },
    viewport: { width: Math.round(vw), height: Math.round(vh), dpr: w.devicePixelRatio || 1 },
    scroll: { top: Math.round(w.scrollY || d.documentElement.scrollTop || 0), height: Math.round(d.documentElement.scrollHeight || 0) },
    total_matched: results.length,
    truncated: results.length > maxEls,
    elements: results.slice(0, maxEls)
  };
})()`, jsString(frameName), refGen, maxEls, includeHidden)
}

func buildInspectH5UIJS(maxEls int) string {
	return fmt.Sprintf(`(() => {
  const maxEls = %d;
  const vw = window.innerWidth || 414;
  const vh = window.innerHeight || 736;
  const nodes = document.querySelectorAll('a, button, input, textarea, select, [role="button"], [onclick]');
  const out = [];
  for (const el of nodes) {
    if (out.length >= maxEls) break;
    const style = window.getComputedStyle(el);
    if (style.display === 'none' || style.visibility === 'hidden' || parseFloat(style.opacity || '1') <= 0.02) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 6 || r.height < 6) continue;
    if (r.bottom <= 0 || r.top >= vh || r.right <= 0 || r.left >= vw) continue;
    out.push({
      tag: el.tagName.toLowerCase(),
      role: (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA') ? 'input' : 'button',
      text: (el.innerText || el.value || '').replace(/\s+/g, ' ').trim().slice(0, 60),
      placeholder: el.getAttribute('placeholder') || '',
      rect: { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) }
    });
  }
  return { ok: true, title: document.title, url: location.href, elements: out };
})()`, maxEls)
}

func (s *Service) inspectActiveUI(ctx context.Context, conn *cdp.Session, auto *SessionAutomation, activeFrameName, activeRoute string, activeWebviewID int, h5Contexts []cdp.ExecutionContext, maxEls int, includeHidden bool) (map[string]any, error) {
	var raw struct {
		OK           bool   `json:"ok"`
		Error        string `json:"error"`
		FrameName    string `json:"frame_name"`
		FrameRect    struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
			W float64 `json:"w"`
			H float64 `json:"h"`
		} `json:"frame_rect"`
		Viewport     map[string]any `json:"viewport"`
		Scroll       map[string]any `json:"scroll"`
		TotalMatched int            `json:"total_matched"`
		Truncated    bool           `json:"truncated"`
		Elements     []struct {
			Tag         string `json:"tag"`
			Role        string `json:"role"`
			Text        string `json:"text"`
			Value       string `json:"value"`
			Placeholder string `json:"placeholder"`
			OpenType    string `json:"open_type"`
			EventHint   string `json:"event_hint"`
			Disabled    bool   `json:"disabled"`
			InViewport  bool   `json:"in_viewport"`
			Rect        struct {
				X float64 `json:"x"`
				Y float64 `json:"y"`
				W float64 `json:"w"`
				H float64 `json:"h"`
			} `json:"rect"`
		} `json:"elements"`
	}
	auto.mu.Lock()
	nextGen := auto.pageGen + 1
	auto.mu.Unlock()

	if err := evalJSON(ctx, conn, 0, buildInspectActiveUIJS(activeFrameName, nextGen, maxEls, includeHidden), false, &raw); err != nil {
		return nil, err
	}
	if !raw.OK {
		return nil, fmt.Errorf("%s", raw.Error)
	}

	refs := make([]uiRef, 0, len(raw.Elements))
	publicEls := make([]map[string]any, 0, len(raw.Elements))
	for i, el := range raw.Elements {
		refID := fmt.Sprintf("@e%d", i+1)
		refs = append(refs, uiRef{
			Ref:       refID,
			FrameName: raw.FrameName,
			Route:     activeRoute,
			WebviewID: activeWebviewID,
			PageGen:   nextGen,
			Tag:       el.Tag,
			Role:      el.Role,
			Text:      el.Text,
			OpenType:  el.OpenType,
			X:         el.Rect.X,
			Y:         el.Rect.Y,
			W:         el.Rect.W,
			H:         el.Rect.H,
			FrameX:    raw.FrameRect.X,
			FrameY:    raw.FrameRect.Y,
		})
		item := map[string]any{
			"ref":         refID,
			"tag":         el.Tag,
			"role":        el.Role,
			"text":        el.Text,
			"in_viewport": el.InViewport,
			"disabled":    el.Disabled,
			"rect":        map[string]any{"x": el.Rect.X, "y": el.Rect.Y, "w": el.Rect.W, "h": el.Rect.H},
		}
		if el.Value != "" {
			item["value"] = el.Value
		}
		if el.Placeholder != "" {
			item["placeholder"] = el.Placeholder
		}
		if el.OpenType != "" {
			item["open_type"] = el.OpenType
		}
		if el.EventHint != "" {
			item["event_hint"] = el.EventHint
		}
		publicEls = append(publicEls, item)
	}

	// If <web-view> H5 contexts are active, also collect interactive H5 elements as @h1..@hN.
	h5Public := []map[string]any{}
	if len(h5Contexts) > 0 {
		h5Ctx := h5Contexts[len(h5Contexts)-1]
		var h5Raw struct {
			OK       bool   `json:"ok"`
			Title    string `json:"title"`
			URL      string `json:"url"`
			Elements []struct {
				Tag         string `json:"tag"`
				Role        string `json:"role"`
				Text        string `json:"text"`
				Placeholder string `json:"placeholder"`
				Rect        struct {
					X float64 `json:"x"`
					Y float64 `json:"y"`
					W float64 `json:"w"`
					H float64 `json:"h"`
				} `json:"rect"`
			} `json:"elements"`
		}
		if err := evalJSON(ctx, conn, h5Ctx.ID, buildInspectH5UIJS(30), false, &h5Raw); err == nil && h5Raw.OK {
			for i, el := range h5Raw.Elements {
				refID := fmt.Sprintf("@h%d", i+1)
				refs = append(refs, uiRef{
					Ref:       refID,
					ContextID: h5Ctx.ID,
					IsH5:      true,
					PageGen:   nextGen,
					Tag:       el.Tag,
					Role:      el.Role,
					Text:      el.Text,
					X:         el.Rect.X,
					Y:         el.Rect.Y,
					W:         el.Rect.W,
					H:         el.Rect.H,
				})
				h5Public = append(h5Public, map[string]any{
					"ref":         refID,
					"context_id":  h5Ctx.ID,
					"tag":         el.Tag,
					"role":        el.Role,
					"text":        el.Text,
					"placeholder": el.Placeholder,
					"rect":        map[string]any{"x": el.Rect.X, "y": el.Rect.Y, "w": el.Rect.W, "h": el.Rect.H},
				})
			}
		}
	}

	auto.setRefs(nextGen, refs)

	out := map[string]any{
		"frame_name":    raw.FrameName,
		"frame_rect":    map[string]any{"x": raw.FrameRect.X, "y": raw.FrameRect.Y, "w": raw.FrameRect.W, "h": raw.FrameRect.H},
		"viewport":      raw.Viewport,
		"scroll":        raw.Scroll,
		"total_matched": raw.TotalMatched,
		"truncated":     raw.Truncated,
		"elements":      publicEls,
	}
	if len(h5Public) > 0 {
		out["h5_elements"] = h5Public
	}
	return out, nil
}

func dispatchCDPMouseClick(ctx context.Context, conn *cdp.Session, x, y float64) error {
	rx := math.Round(x*10) / 10
	ry := math.Round(y*10) / 10
	if _, err := conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": rx, "y": ry, "button": "none",
	}, ""); err != nil {
		return err
	}
	if _, err := conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": rx, "y": ry, "button": "left", "buttons": 1, "clickCount": 1,
	}, ""); err != nil {
		return err
	}
	time.Sleep(35 * time.Millisecond)
	_, err := conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": rx, "y": ry, "button": "left", "buttons": 0, "clickCount": 1,
	}, "")
	return err
}

func resolveLiveRefInActiveFrameJS(frameName, ref string, expectedGen int, expectedTag, expectedText string) string {
	return fmt.Sprintf(`(() => {
  const wantFrame = %s;
  const wantRef = %s;
  const wantGen = %d;
  const wantTag = %s;
  const wantText = %s;

  let pf = wantFrame ? document.querySelector('iframe[name="' + wantFrame + '"]') : null;
  if (!pf) {
    const appFrame = document.querySelector('iframe[name=appContext]');
    const aw = (appFrame && appFrame.contentWindow) || window;
    const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
    const top = pages.length ? pages[pages.length - 1] : null;
    const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
    if (wid > 0) pf = document.querySelector('iframe[name="page-frame_' + wid + '"]');
  }
  if (!pf) pf = document.querySelector('iframe.page_frame');
  if (!pf || !pf.contentWindow || !pf.contentDocument) return { ok: false, fallback: true };

  const w = pf.contentWindow;
  const reg = w.__wmpfRefNodes;
  if (!reg || reg.gen !== wantGen || !reg.map || !(wantRef in reg.map)) {
    return { ok: false, fallback: true };
  }
  const el = reg.map[wantRef];
  if (!el || !el.isConnected) {
    return { ok: false, stale: true, error: '元素引用 ' + wantRef + ' 对应的 DOM 节点已移除，请重新调用 applet.inspect(depth="ui")' };
  }
  const actualTag = (el.tagName || '').toLowerCase();
  const rawActual = (el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim();
  const actualText = rawActual.length > 60 ? rawActual.slice(0, 60) + '...' : rawActual;
  if (wantTag && actualTag && actualTag !== wantTag.toLowerCase()) {
    return {
      ok: false,
      mismatch: true,
      expected_tag: wantTag,
      actual_tag: actualTag,
      expected_text: wantText,
      actual_text: actualText,
      error: '元素引用 ' + wantRef + ' 标签已变更（原 ' + wantTag + '，现 ' + actualTag + '），已阻止误点'
    };
  }
  // Guard against in-place reactive DOM reuse (e.g. uni-app/Vue mutating button text
  // from "去水印" to "粘贴链接") while allowing editable input/textarea values to change.
  const isEditable = actualTag === 'wx-input' || actualTag === 'input' || actualTag === 'wx-textarea' || actualTag === 'textarea';
  if (!isEditable && wantText && actualText && actualText !== wantText && !actualText.includes(wantText) && !wantText.includes(actualText)) {
    return {
      ok: false,
      mismatch: true,
      expected_tag: wantTag,
      actual_tag: actualTag,
      expected_text: wantText,
      actual_text: actualText,
      error: '元素引用 ' + wantRef + ' 内容已漂移（原 "' + wantText + '"，现 "' + actualText + '"），已阻止静默误点'
    };
  }
  try {
    const st = w.getComputedStyle(el);
    if (st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity || '1') <= 0.02) {
      return { ok: false, stale: true, error: '元素引用 ' + wantRef + ' 当前已隐藏，请重新调用 applet.inspect(depth="ui")' };
    }
  } catch (e) {}
  try { el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' }); } catch (e) {}
  const fr = pf.getBoundingClientRect();
  const r = el.getBoundingClientRect();
  if (r.width < 2 || r.height < 2) {
    return { ok: false, stale: true, error: '元素引用 ' + wantRef + ' 当前尺寸为空，请重新调用 applet.inspect(depth="ui")' };
  }
  return {
    ok: true,
    x: fr.left + r.left + r.width / 2,
    y: fr.top + r.top + r.height / 2,
    rect: { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) }
  };
})()`, jsString(frameName), jsString(ref), expectedGen, jsString(expectedTag), jsString(expectedText))
}

func locateElementInActiveFrameJS(text, selector, matchMode string, index int) string {
	return fmt.Sprintf(`(() => {
  const wantText = %s;
  const wantSel = %s;
  const matchMode = %s;
  const wantIdx = %d;

  const appFrame = document.querySelector('iframe[name=appContext]');
  const aw = (appFrame && appFrame.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
  let pf = wid > 0 ? document.querySelector('iframe[name="page-frame_' + wid + '"]') : null;
  if (!pf) pf = document.querySelector('iframe.page_frame');
  if (!pf || !pf.contentDocument || !pf.contentDocument.body) return { ok: false, code: 'capability_unavailable', error: 'active page-frame missing (当前目标如小游戏/Canvas 无 WXML DOM 树，请改用 applet.screenshot(mode="window") + applet.act(action="tap_xy", coord_space="window"))' };

  const d = pf.contentDocument;
  const w = pf.contentWindow;
  const interactiveTags = new Set(['wx-button','button','wx-navigator','a','wx-input','input','wx-textarea','textarea','wx-switch','wx-checkbox','wx-radio','wx-picker']);
  const matches = [];
  const walk = root => {
    if (!root) return;
    const nodes = root.querySelectorAll ? root.querySelectorAll('*') : [];
    for (const el of nodes) {
      if (el.shadowRoot) walk(el.shadowRoot);
      let style;
      try { style = w.getComputedStyle(el); } catch (e) { continue; }
      if (style.display === 'none' || style.visibility === 'hidden' || parseFloat(style.opacity || '1') <= 0.02) continue;
      const r = el.getBoundingClientRect();
      if (r.width < 2 || r.height < 2) continue;
      const tag = el.tagName.toLowerCase();
      const interactive = interactiveTags.has(tag) || style.cursor === 'pointer' || el.getAttribute('role') === 'button' || typeof el.onclick === 'function';
      if (wantSel) {
        try { if (el.matches(wantSel)) matches.push({ el, exact: true, interactive, txt: (el.innerText || el.textContent || '').replace(/\s+/g, ' ').trim(), area: r.width * r.height }); } catch (e) {}
      } else if (wantText) {
        const txt = (el.innerText || el.textContent || el.getAttribute('placeholder') || '').replace(/\s+/g, ' ').trim();
        if (!txt) continue;
        const isExact = txt === wantText;
        if (matchMode === 'exact') {
          if (isExact) matches.push({ el, exact: true, interactive, txt, area: r.width * r.height });
        } else if (isExact || txt.includes(wantText)) {
          matches.push({ el, exact: isExact, interactive, txt, area: r.width * r.height });
        }
      }
    }
  };
  walk(d.body);
  if (matches.length === 0) return { ok: false, error: matchMode === 'exact' ? '未找到精确匹配元素' : '未找到匹配元素' };

  // Prioritize exact text match > interactive control > shorter text > smallest area.
  if (wantText && !wantSel && matches.length > 1) {
    matches.sort((a, b) => {
      if (a.exact !== b.exact) return a.exact ? -1 : 1;
      if (a.interactive !== b.interactive) return a.interactive ? -1 : 1;
      if (a.txt.length !== b.txt.length) return a.txt.length - b.txt.length;
      return a.area - b.area;
    });
  }
  const picked = matches[Math.min(Math.max(0, wantIdx), matches.length - 1)];
  const el = picked.el;
  try { el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' }); } catch (e) {}
  const fr = pf.getBoundingClientRect();
  const r = el.getBoundingClientRect();
  if (r.width < 2 || r.height < 2) return { ok: false, error: '匹配元素尺寸为空' };
  const ambiguous = [];
  if (wantText && !wantSel && !picked.exact && matches.length > 1) {
    const seen = new Set();
    for (const m of matches) {
      const label = m.txt.slice(0, 48);
      if (seen.has(label)) continue;
      seen.add(label);
      const mr = m.el.getBoundingClientRect();
      ambiguous.push({ text: label, tag: m.el.tagName.toLowerCase(), rect: { x: Math.round(mr.left), y: Math.round(mr.top), w: Math.round(mr.width), h: Math.round(mr.height) } });
      if (ambiguous.length >= 3) break;
    }
  }
  return {
    ok: true,
    tag: el.tagName.toLowerCase(),
    text: picked.txt.slice(0, 60),
    match_type: picked.exact ? 'exact' : 'contains',
    matched_count: matches.length,
    ambiguous_candidates: ambiguous,
    x: fr.left + r.left + r.width / 2,
    y: fr.top + r.top + r.height / 2,
    rect: { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) }
  };
})()`, jsString(text), jsString(selector), jsString(matchMode), index)
}

func (s *Service) actTap(ctx context.Context, conn *cdp.Session, auto *SessionAutomation, beforeSnap causalSnap, args map[string]any) (map[string]any, error) {
	ref := strings.TrimSpace(str(args, "ref"))
	text := strings.TrimSpace(str(args, "text"))
	selector := strings.TrimSpace(str(args, "selector"))
	matchMode := strings.ToLower(strings.TrimSpace(str(args, "match_mode")))
	index := integer(args, "index")

	if ref == "" && text == "" && selector == "" {
		return map[string]any{"ok": false, "error": "tap 需要 ref（如 @e1）、text 或 selector"}, nil
	}

	if ref != "" {
		r, curGen, ok := auto.getRef(ref)
		if !ok {
			return map[string]any{"ok": false, "code": "stale_ref", "error": "未找到元素引用 " + ref + "，请先调用 applet.inspect(depth='ui')"}, nil
		}
		if r.PageGen != curGen {
			return map[string]any{"ok": false, "code": "stale_ref", "error": "元素引用已过期，请先重新调用 applet.inspect(depth='ui')"}, nil
		}
		if !r.IsH5 && ((r.Route != "" && beforeSnap.Route != "" && r.Route != beforeSnap.Route) ||
			(r.WebviewID > 0 && beforeSnap.WebviewID > 0 && r.WebviewID != beforeSnap.WebviewID)) {
			return map[string]any{
				"ok":            false,
				"code":          "stale_ref",
				"ref_route":     r.Route,
				"current_route": beforeSnap.Route,
				"error":         fmt.Sprintf("元素引用 %s 属于页面 %s，当前已切换至 %s，请重新调用 applet.inspect(depth='ui')", ref, r.Route, beforeSnap.Route),
			}, nil
		}
		if r.IsH5 && r.ContextID > 0 {
			expr := fmt.Sprintf(`(() => {
  const el = document.elementFromPoint(%f, %f);
  if (!el) return {ok:false, error:'H5 element not found at point'};
  el.click();
  return {ok:true, tag:el.tagName.toLowerCase(), text:(el.innerText||'').trim().slice(0,60)};
})()`, r.X+r.W/2, r.Y+r.H/2)
			var res map[string]any
			if err := evalJSON(ctx, conn, r.ContextID, expr, false, &res); err != nil {
				return nil, err
			}
			return res, nil
		}
		snapX := r.FrameX + r.X + r.W/2
		snapY := r.FrameY + r.Y + r.H/2
		vx, vy := snapX, snapY
		liveResolved := false
		var liveRect map[string]any
		var live struct {
			OK           bool           `json:"ok"`
			Stale        bool           `json:"stale"`
			Mismatch     bool           `json:"mismatch"`
			Fallback     bool           `json:"fallback"`
			Error        string         `json:"error"`
			ExpectedTag  string         `json:"expected_tag"`
			ActualTag    string         `json:"actual_tag"`
			ExpectedText string         `json:"expected_text"`
			ActualText   string         `json:"actual_text"`
			X            float64        `json:"x"`
			Y            float64        `json:"y"`
			Rect         map[string]any `json:"rect"`
		}
		if err := evalJSON(ctx, conn, 0, resolveLiveRefInActiveFrameJS(r.FrameName, ref, r.PageGen, r.Tag, r.Text), false, &live); err != nil {
			// Never fall back to the coordinates captured at inspect time: the page
			// may have navigated, reloaded, or lost its ref registry, so the old
			// point can land on a completely different control. Fail closed.
			return map[string]any{
				"ok":    false,
				"code":  "stale_ref",
				"ref":   ref,
				"error": "无法在当前页面校验元素引用：" + err.Error(),
				"hint":  "页面可能已切换或正在重载，请重新调用 applet.inspect(depth='ui') 获取最新 @eN，或改用 text=... 精确点击",
			}, nil
		}
		if live.Mismatch {
			return map[string]any{
				"ok":            false,
				"code":          "ref_mismatch",
				"ref":           ref,
				"expected_tag":  live.ExpectedTag,
				"actual_tag":    live.ActualTag,
				"expected_text": live.ExpectedText,
				"actual_text":   live.ActualText,
				"error":         live.Error,
				"hint":          "页面内元素已动态变更，请重新调用 applet.inspect(depth='ui') 获取最新 @eN 或改用 text=... 精确点击",
			}, nil
		}
		if live.Stale {
			return map[string]any{
				"ok":    false,
				"code":  "stale_ref",
				"ref":   ref,
				"error": live.Error,
				"hint":  "请重新调用 applet.inspect(depth='ui') 刷新元素引用",
			}, nil
		}
		if !live.OK {
			// fallback: the frame or the __wmpfRefNodes registry disappeared while
			// the generation still matched (concurrent inspect, in-place webview
			// reload, or a transient evaluate). Clicking the stale point silently
			// is worse than failing, because the caller sees ok=true.
			return map[string]any{
				"ok":       false,
				"code":     "stale_ref",
				"ref":      ref,
				"fallback": true,
				"error":    "元素引用在当前页面已失效（页面帧或引用注册表已重建），已阻止按旧坐标点击",
				"hint":     "请重新调用 applet.inspect(depth='ui') 获取最新 @eN，或改用 text=... 精确点击",
			}, nil
		}
		vx, vy = live.X, live.Y
		liveResolved = true
		liveRect = live.Rect
		if err := dispatchCDPMouseClick(ctx, conn, vx, vy); err != nil {
			return nil, err
		}
		res := map[string]any{
			"ok":            true,
			"ref":           ref,
			"tag":           r.Tag,
			"text":          r.Text,
			"live_resolved": liveResolved,
			"point":         map[string]any{"x": math.Round(vx), "y": math.Round(vy)},
		}
		if liveRect != nil {
			res["rect"] = liveRect
		}
		if liveResolved {
			if drift := math.Round(math.Hypot(vx-snapX, vy-snapY)); drift >= 2 {
				res["drift_px"] = drift
			}
		}
		return res, nil
	}

	var loc struct {
		OK                  bool             `json:"ok"`
		Code                string           `json:"code"`
		Error               string           `json:"error"`
		Tag                 string           `json:"tag"`
		Text                string           `json:"text"`
		MatchType           string           `json:"match_type"`
		MatchedCount        int              `json:"matched_count"`
		AmbiguousCandidates []map[string]any `json:"ambiguous_candidates"`
		X                   float64          `json:"x"`
		Y                   float64          `json:"y"`
		Rect                map[string]any   `json:"rect"`
	}
	if err := evalJSON(ctx, conn, 0, locateElementInActiveFrameJS(text, selector, matchMode, index), false, &loc); err != nil {
		return nil, err
	}
	if !loc.OK {
		out := map[string]any{"ok": false, "error": loc.Error}
		if loc.Code != "" {
			out["code"] = loc.Code
		}
		return out, nil
	}
	if err := dispatchCDPMouseClick(ctx, conn, loc.X, loc.Y); err != nil {
		return nil, err
	}
	res := map[string]any{
		"ok":            true,
		"tag":           loc.Tag,
		"text":          loc.Text,
		"match_type":    loc.MatchType,
		"matched_count": loc.MatchedCount,
		"point":         map[string]any{"x": math.Round(loc.X), "y": math.Round(loc.Y)},
		"rect":          loc.Rect,
	}
	if len(loc.AmbiguousCandidates) > 0 {
		res["ambiguous_candidates"] = loc.AmbiguousCandidates
	}
	return res, nil
}

func ensureInputFocusedJS(localX, localY float64) string {
	return fmt.Sprintf(`(() => {
  const lx = %f, ly = %f;
  const appFrame = document.querySelector('iframe[name=appContext]');
  const aw = (appFrame && appFrame.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
  let pf = wid > 0 ? document.querySelector('iframe[name="page-frame_' + wid + '"]') : document.querySelector('iframe.page_frame');
  const d = pf && pf.contentDocument;
  if (!d) return { focused: false, tag: '' };
  const deepActive = () => {
    let ae = d.activeElement;
    while (ae && ae.shadowRoot && ae.shadowRoot.activeElement) ae = ae.shadowRoot.activeElement;
    return ae;
  };
  const isEditable = el => {
    if (!el) return false;
    const t = (el.tagName || '').toLowerCase();
    return t === 'input' || t === 'textarea' || el.isContentEditable;
  };
  let ae = deepActive();
  if (isEditable(ae)) return { focused: true, tag: ae.tagName.toLowerCase() };

  const findInnerInput = root => {
    if (!root) return null;
    if (isEditable(root)) return root;
    if (root.shadowRoot) {
      const inner = findInnerInput(root.shadowRoot);
      if (inner) return inner;
    }
    if (root.querySelector) {
      const direct = root.querySelector('input, textarea');
      if (direct) return direct;
      const all = root.querySelectorAll('*');
      for (const c of all) {
        if (c.shadowRoot) {
          const hit = findInnerInput(c.shadowRoot);
          if (hit) return hit;
        }
      }
    }
    return null;
  };

  let hit = d.elementFromPoint(lx, ly);
  let target = null;
  let cur = hit;
  for (let i = 0; cur && i < 6; i++) {
    target = findInnerInput(cur);
    if (target) break;
    const tag = (cur.tagName || '').toLowerCase();
    if (tag === 'wx-input' || tag === 'wx-textarea') {
      try { cur.click(); } catch (e) {}
      target = findInnerInput(cur);
      if (target) break;
    }
    cur = cur.parentElement || (cur.getRootNode && cur.getRootNode().host);
  }
  if (target) {
    try { target.focus(); } catch (e) {}
    try { target.click(); } catch (e) {}
  }
  ae = deepActive();
  return { focused: isEditable(ae), tag: ae ? (ae.tagName || '').toLowerCase() : '' };
})()`, localX, localY)
}

func syncAndReadbackInputJS(expectedValue string, submit bool) string {
	return fmt.Sprintf(`(() => {
  const expected = %s;
  const doSubmit = %t;
  const appFrame = document.querySelector('iframe[name=appContext]');
  const aw = (appFrame && appFrame.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
  let pf = wid > 0 ? document.querySelector('iframe[name="page-frame_' + wid + '"]') : document.querySelector('iframe.page_frame');
  const d = pf && pf.contentDocument;
  const w = pf && pf.contentWindow;
  if (!d) return { value: '', tag: '', synced: false };

  let ae = d.activeElement;
  while (ae && ae.shadowRoot && ae.shadowRoot.activeElement) ae = ae.shadowRoot.activeElement;
  if (!ae) return { value: '', tag: '', synced: false };
  const tag = (ae.tagName || '').toLowerCase();
  const isInput = tag === 'input' || tag === 'textarea';
  if (!isInput) return { value: '', tag: tag, synced: false };

  // Ensure the DOM input holds expected value (fallback if insertText missed).
  if (String(ae.value != null ? ae.value : '') !== expected) {
    try {
      const proto = tag === 'textarea' ? w.HTMLTextAreaElement.prototype : w.HTMLInputElement.prototype;
      const desc = Object.getOwnPropertyDescriptor(proto, 'value');
      if (desc && desc.set) desc.set.call(ae, expected);
      else ae.value = expected;
    } catch (e) {
      ae.value = expected;
    }
  }

  // Dispatch standard InputEvent/Event so Exparser <wx-input> / uni-app v-model / Taro sync to AppService page.data.
  let dispatched = false;
  try {
    const ie = new w.InputEvent('input', { bubbles: true, composed: true, cancelable: false, data: expected, inputType: 'insertText' });
    ae.dispatchEvent(ie);
    dispatched = true;
  } catch (e) {
    try {
      ae.dispatchEvent(new w.Event('input', { bubbles: true, composed: true }));
      dispatched = true;
    } catch (_) {}
  }
  try {
    ae.dispatchEvent(new w.Event('change', { bubbles: true, composed: true }));
  } catch (e) {}

  // Also notify enclosing wx-input / wx-textarea Exparser element if present.
  let host = ae;
  for (let i = 0; host && i < 6; i++) {
    const ht = (host.tagName || '').toLowerCase();
    if (ht === 'wx-input' || ht === 'wx-textarea') {
      try {
        if (host.__wxElement && typeof host.__wxElement.triggerEvent === 'function') {
          host.__wxElement.triggerEvent('input', { value: expected, cursor: expected.length, keyCode: 0 });
          if (doSubmit) {
            host.__wxElement.triggerEvent('confirm', { value: expected });
          }
        }
      } catch (e) {}
      try {
        host.dispatchEvent(new w.CustomEvent('input', { bubbles: true, composed: true, detail: { value: expected, cursor: expected.length, keyCode: 0 } }));
        if (doSubmit) {
          host.dispatchEvent(new w.CustomEvent('confirm', { bubbles: true, composed: true, detail: { value: expected } }));
        }
      } catch (e) {}
      break;
    }
    host = host.parentElement || (host.getRootNode && host.getRootNode().host);
  }

  return { value: String(ae.value != null ? ae.value : ''), tag: tag, synced: dispatched };
})()`, jsString(expectedValue), submit)
}

func (s *Service) actInput(ctx context.Context, conn *cdp.Session, auto *SessionAutomation, beforeSnap causalSnap, args map[string]any) (map[string]any, error) {
	value, hasVal := args["value"].(string)
	if !hasVal {
		return map[string]any{"ok": false, "error": "input 需要 value 字符串"}, nil
	}
	clearFirst := true
	if b, ok := args["clear"].(bool); ok {
		clearFirst = b
	}
	submit := boolean(args, "submit")

	// Locate and click the input element to give it native focus.
	tapRes, err := s.actTap(ctx, conn, auto, beforeSnap, args)
	if err != nil {
		return nil, err
	}
	if tapRes == nil || tapRes["ok"] != true {
		return tapRes, nil
	}
	time.Sleep(80 * time.Millisecond)

	// Extract local coordinates within the page-frame (best-effort) and ensure
	// the inner <input>/<textarea> actually holds focus before inserting text.
	var tapX, tapY float64
	if pt, ok := tapRes["point"].(map[string]any); ok {
		tapX, _ = pt["x"].(float64)
		tapY, _ = pt["y"].(float64)
	}
	localX, localY := tapX, tapY
	if rc, ok := tapRes["rect"].(map[string]any); ok {
		rx, _ := rc["x"].(float64)
		ry, _ := rc["y"].(float64)
		rw, _ := rc["w"].(float64)
		rh, _ := rc["h"].(float64)
		if rw > 0 && rh > 0 {
			localX, localY = rx+rw/2, ry+rh/2
		}
	} else if ref := strings.TrimSpace(str(args, "ref")); ref != "" {
		if r, _, ok := auto.getRef(ref); ok {
			localX, localY = r.X+r.W/2, r.Y+r.H/2
		}
	}

	var focusRes struct {
		Focused bool   `json:"focused"`
		Tag     string `json:"tag"`
	}
	_ = evalJSON(ctx, conn, 0, ensureInputFocusedJS(localX, localY), false, &focusRes)
	if !focusRes.Focused && tapX > 0 && tapY > 0 {
		// One retry click in case the first tap only woke up <wx-input>'s inner native <input>.
		_ = dispatchCDPMouseClick(ctx, conn, tapX, tapY)
		time.Sleep(100 * time.Millisecond)
		_ = evalJSON(ctx, conn, 0, ensureInputFocusedJS(localX, localY), false, &focusRes)
	}

	if clearFirst {
		// Select all (Ctrl+A) then Backspace via CDP Input events.
		_, _ = conn.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "rawKeyDown", "key": "a", "code": "KeyA", "windowsVirtualKeyCode": 65, "modifiers": 2,
		}, "")
		_, _ = conn.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyUp", "key": "a", "code": "KeyA", "windowsVirtualKeyCode": 65, "modifiers": 2,
		}, "")
		_, _ = conn.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "rawKeyDown", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8,
		}, "")
		_, _ = conn.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyUp", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8,
		}, "")
	}

	if value != "" {
		if _, err := conn.Send(ctx, "Input.insertText", map[string]any{"text": value}, ""); err != nil {
			return nil, err
		}
	}
	time.Sleep(40 * time.Millisecond)

	// Dispatch input/change events so Exparser / uni-app / Taro sync to AppService page.data,
	// and read back the focused input's actual value.
	var readback struct {
		Value  string `json:"value"`
		Tag    string `json:"tag"`
		Synced bool   `json:"synced"`
	}
	_ = evalJSON(ctx, conn, 0, syncAndReadbackInputJS(value, submit), false, &readback)

	if submit {
		time.Sleep(40 * time.Millisecond)
		_, _ = conn.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "rawKeyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13,
		}, "")
		_, _ = conn.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13,
		}, "")
	}

	// Never report fake ok:true when input failed to focus or write a non-empty value.
	isInputTag := readback.Tag == "input" || readback.Tag == "textarea"
	if !isInputTag || (value != "" && readback.Value == "") {
		return map[string]any{
			"ok":             false,
			"code":           "input_not_focused",
			"error":          fmt.Sprintf("输入框未成功获焦或未写入值（readback_tag=%q, readback_value=%q）", readback.Tag, readback.Value),
			"input_value":    value,
			"readback_value": readback.Value,
			"readback_tag":   readback.Tag,
			"submitted":      submit,
			"point":          tapRes["point"],
		}, nil
	}

	return map[string]any{
		"ok":             true,
		"input_value":    value,
		"readback_value": readback.Value,
		"readback_tag":   readback.Tag,
		"event_synced":   readback.Synced,
		"submitted":      submit,
		"point":          tapRes["point"],
	}, nil
}

func (s *Service) actScroll(ctx context.Context, conn *cdp.Session, auto *SessionAutomation, args map[string]any) (map[string]any, error) {
	dir := strings.ToLower(strings.TrimSpace(str(args, "direction")))
	if dir == "" {
		dir = "down"
	}
	dist := integer(args, "distance")
	if dist <= 0 {
		dist = 420
	}
	toText := strings.TrimSpace(str(args, "to_text"))
	containerRef := strings.TrimSpace(str(args, "container_ref"))

	if containerRef != "" {
		r, _, ok := auto.getRef(containerRef)
		if !ok {
			return map[string]any{"ok": false, "code": "stale_ref", "error": "未找到容器引用 " + containerRef}, nil
		}
		cx, cy := r.FrameX+r.X+r.W/2, r.FrameY+r.Y+r.H/2
		dx, dy := 0.0, float64(dist)
		switch dir {
		case "up":
			dy = -float64(dist)
		case "left":
			dx, dy = -float64(dist), 0
		case "right":
			dx, dy = float64(dist), 0
		}
		_, err := conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseWheel", "x": cx, "y": cy, "deltaX": dx, "deltaY": dy,
		}, "")
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "container_ref": containerRef, "direction": dir, "distance": dist}, nil
	}

	expr := fmt.Sprintf(`(() => {
  const dir = %s;
  const dist = %d;
  const toText = %s;
  const appFrame = document.querySelector('iframe[name=appContext]');
  const aw = (appFrame && appFrame.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
  let pf = wid > 0 ? document.querySelector('iframe[name="page-frame_' + wid + '"]') : document.querySelector('iframe.page_frame');
  if (!pf || !pf.contentWindow || !pf.contentDocument) return {ok:false, code:'capability_unavailable', error:'active page-frame missing (当前目标如小游戏/Canvas 无 WXML DOM 树，不支持 DOM 滚动)', hint:'请改用 applet.act(action="swipe", coord_space="window") 进行窗口手势滑动'};
  const w = pf.contentWindow, d = pf.contentDocument;
  const beforeY = Math.round(w.scrollY || d.documentElement.scrollTop || 0);
  if (toText) {
    const all = d.body.querySelectorAll('*');
    for (const el of all) {
      const t = (el.innerText || '').trim();
      if (t && t.includes(toText)) {
        try { el.scrollIntoView({ block: 'center', behavior: 'instant' }); } catch (e) {}
        const afterY = Math.round(w.scrollY || d.documentElement.scrollTop || 0);
        return {ok:true, scrolled_to_text:toText, before_y:beforeY, after_y:afterY};
      }
    }
    return {ok:false, error:'未在页面中找到文本: ' + toText};
  }
  let dx = 0, dy = 0;
  if (dir === 'down') dy = dist;
  else if (dir === 'up') dy = -dist;
  else if (dir === 'right') dx = dist;
  else if (dir === 'left') dx = -dist;
  w.scrollBy(dx, dy);
  // Also scroll active wx-scroll-view if page itself did not scroll
  const afterPageY = Math.round(w.scrollY || d.documentElement.scrollTop || 0);
  let scrolledContainer = false;
  if (afterPageY === beforeY && (dy !== 0 || dx !== 0)) {
    const svs = Array.from(d.querySelectorAll('wx-scroll-view, [style*="overflow"]'));
    for (const sv of svs) {
      if (sv.scrollHeight > sv.clientHeight + 10 || sv.scrollWidth > sv.clientWidth + 10) {
        sv.scrollTop += dy;
        sv.scrollLeft += dx;
        scrolledContainer = true;
        break;
      }
    }
  }
  const finalY = Math.round(w.scrollY || d.documentElement.scrollTop || 0);
  return {ok:true, direction:dir, distance:dist, before_y:beforeY, after_y:finalY, scrolled_container:scrolledContainer};
})()`, jsString(dir), dist, jsString(toText))
	var res map[string]any
	if err := evalJSON(ctx, conn, 0, expr, false, &res); err != nil {
		return nil, err
	}
	return res, nil
}
