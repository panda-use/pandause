(function (op, locator, input, extra) {
  const actionable = 'a[href],button,input:not([type=hidden]),select,textarea,summary,[role=button],[role=link],[role=radio],[role=checkbox],[role=tab],[role=menuitem],[role=option],[role=switch],[role=combobox],[contenteditable=""],[contenteditable=true],[tabindex]:not([tabindex="-1"]),[onclick],[draggable=true]'
  const inputRoles = { radio: 'radio', checkbox: 'checkbox', submit: 'button', button: 'button', reset: 'button', image: 'button', range: 'slider' }
  const tagRoles = { a: 'link', button: 'button', summary: 'button', select: 'combobox', textarea: 'textbox' }
  const norm = (s) => (s || '').replace(/\s+/g, ' ').trim()
  const fnv = (s) => {
    let h = 0x811c9dc5
    for (const b of new TextEncoder().encode(norm(s).toLowerCase())) h = Math.imul(h ^ b, 0x01000193)
    return (h >>> 0).toString(16).padStart(8, '0')
  }
  const quote = (v) => '"' + String(v).replace(/[\\"]/g, '\\$&') + '"'
  function unique(selector, root) {
    return (root || document).querySelectorAll(selector).length === 1
  }
  function volatile(v) {
    if (/_r_[0-9a-z]+_|[:«»]|\d{5,}|^[0-9a-f]{8}$|[0-9a-f]{12,}|^(ember\d+|mui-\d+|react-select-\d+|radix-)|ui-id-\d+/i.test(v)) return true
    if (/^[A-Z0-9]{6,10}$/.test(v) && (/\d/.test(v) || !/[AEIOU]/.test(v))) return true
    if (/^id[A-Za-z0-9]{7,}$/.test(v) && /[A-Z].*[A-Z]|[a-z][A-Z]|\d/.test(v.slice(2))) return true
    return /^[A-Za-z0-9]{8,}$/.test(v) && /[a-z]/.test(v) && /[A-Z]/.test(v) && /\d/.test(v) && (/[A-Z]{2}|\d[A-Za-z]/.test(v) || (v.length <= 12 && /[A-Z].*[A-Z]/.test(v)))
  }
  const tag = (el) => (typeof el?.tagName === 'string' ? el.tagName : el?.nodeName || '').toLowerCase()
  const attr = (el, name) => el.getAttribute(name) || ''

  function role(el) {
    if (attr(el, 'role')) return attr(el, 'role')
    if (tag(el) === 'input') return inputRoles[el.type] || 'textbox'
    return tagRoles[tag(el)] || (el.isContentEditable ? 'textbox' : 'generic')
  }

  const hasWord = (s) => /[a-z0-9]/i.test(s || '')
  const genericLink = /^(view|edit|details|select|open|more|next|prev)$/i
  const labelOf = (el) => el.labels?.[0] || el.closest('label')

  function label(el) {
    const root = el.getRootNode()
    const byId = (id) => (root.getElementById ? root.getElementById(id) : document.getElementById(id))?.textContent
    const referenced = attr(el, 'aria-labelledby').split(/\s+/).map(byId)
    const lblEl = labelOf(el)
    const lblRaw = lblEl ? norm(lblEl.textContent) : ''
    const lblText = lblEl && (hasWord(lblRaw) ? lblRaw : (attr(lblEl, 'aria-label') || lblEl.title))
    const radioId = el.type === 'radio' && el.id && !volatile(el.id) ? el.id : ''
    const field = /^(input|select|textarea)$/.test(tag(el)) && (el.placeholder || el.title || radioId || el.name || attr(el, 'value'))
    const image = el.querySelector('img[alt],[aria-label]')
    const candidates = [attr(el, 'aria-label'), referenced.join(' '), lblText, field, el.textContent, image && (image.alt || attr(image, 'aria-label')), el.title, lblRaw]
    let out = (candidates.map(norm).find(Boolean) || '').slice(0, 120)
    if (el.type === 'radio') {
      const legend = norm(el.closest('fieldset')?.querySelector('legend')?.textContent || '')
      if (legend && out && !out.toLowerCase().includes(legend.toLowerCase())) out = (legend + ': ' + out).slice(0, 120)
    }
    return out
  }

  function compactHref(el, lbl) {
    if (tag(el) !== 'a') return ''
    const raw = attr(el, 'href').trim()
    if (!raw || raw.startsWith('#') || /^(javascript|mailto|tel):/i.test(raw)) return ''
    if (lbl.length >= 4 && !genericLink.test(lbl)) return ''
    try {
      const u = new URL(raw, location.href)
      const samePath = u.origin === location.origin && u.pathname === location.pathname
      const rel = samePath ? u.search : (u.origin === location.origin ? u.pathname : u.hostname + u.pathname)
      if (!rel || rel === '/') return ''
      return rel.slice(0, 40)
    } catch {
      return ''
    }
  }

  function anchor(el, root) {
    for (const a of el.attributes) {
      if (a.value && !volatile(a.value) && /^data-(test|qa|cy|e2e|ui|autom(ation)?)(-?id)?$/.test(a.name)) {
        const tested = '[' + a.name + '=' + quote(a.value) + ']'
        if (unique(tested, root)) return tested
      }
    }
    const checkable = el.type === 'radio' || el.type === 'checkbox'
    const valAttr = checkable && attr(el, 'value') ? '[value=' + quote(attr(el, 'value')) + ']' : ''
    const named = attr(el, 'name') && !volatile(attr(el, 'name')) ? tag(el) + '[name=' + quote(attr(el, 'name')) + ']' + valAttr : ''
    const isControl = /^(input|select|textarea)$/.test(tag(el))
    if (isControl && named && unique(named, root)) return named
    if (el.id && !volatile(el.id) && unique('#' + CSS.escape(el.id), root)) return '#' + CSS.escape(el.id)
    if (!isControl && named && unique(named, root)) return named
    const aria = attr(el, 'aria-label')
    if (aria && aria.length <= 80 && !/[\r\n]/.test(aria) && !volatile(aria)) {
      const labeled = tag(el) + '[aria-label=' + quote(aria) + ']'
      if (unique(labeled, root)) return labeled
    }
    return ''
  }

  function locate(el, root) {
    const steps = []
    const stop = root && root.nodeType === 11 ? root : (root?.documentElement || document.documentElement)
    for (let node = el; node && node !== stop; node = node.parentNode) {
      if (node.nodeType !== 1) break
      const found = anchor(node, root)
      if (found) return [found, ...steps].join(' > ')
      const parent = node.parentNode
      const twins = parent ? [...parent.children].filter((sibling) => sibling.tagName === node.tagName) : []
      steps.unshift(twins.length > 1 ? tag(node) + ':nth-of-type(' + (twins.indexOf(node) + 1) + ')' : tag(node))
    }
    return root && root.nodeType === 11 ? steps.join(' > ') : ['html', ...steps].join(' > ')
  }

  function resolve(path) {
    if (!path) return null
    if (!path.includes(' >>')) return document.querySelector(path)
    const parts = path.split(/ (>>>?) /)
    let root = document
    let el = null
    for (let i = 0; i < parts.length; i += 2) {
      if (!root) return null
      el = root.querySelector(parts[i])
      if (!el) return null
      const sep = parts[i + 1]
      if (sep === '>>>') root = el.shadowRoot
      else if (sep === '>>') root = el.contentDocument
    }
    return el
  }

  function value(el) {
    if (tag(el) === 'select') {
      const opts = [...el.options].map((o) => norm(o.textContent)).filter(Boolean)
      const cur = norm(el.selectedOptions?.[0]?.textContent || '')
      const list = opts.slice(0, 8).join('|') + (opts.length > 8 ? '|...' : '')
      return (cur + (list ? ' [' + list + ']' : '')).slice(0, 120)
    }
    const typed = /^(textbox|searchbox|combobox)$/.test(role(el)) && el.value
    const states = {
      checked: el.checked || attr(el, 'aria-checked') === 'true',
      selected: el.selected || attr(el, 'aria-selected') === 'true',
      disabled: el.matches(':disabled') || attr(el, 'aria-disabled') === 'true',
      expanded: attr(el, 'aria-expanded') === 'true' || el.parentElement?.open && tag(el) === 'summary',
    }
    return [...Object.keys(states).filter((state) => states[state]), typed || ''].join(' ').trim()
  }

  function actions(el) {
    const r = role(el)
    const list = []
    if (r === 'textbox' || r === 'searchbox' || el.isContentEditable || (r === 'combobox' && /^(input|textarea)$/.test(tag(el)))) list.push('type')
    else if (tag(el) === 'select') list.push('select')
    else list.push('click')
    if (el.draggable || attr(el, 'draggable') === 'true') list.push('drag')
    if (el.scrollHeight > el.clientHeight + 20) list.push('scroll')
    return list
  }

  function bounds(el) {
    const box = el.getBoundingClientRect()
    const vw = window.innerWidth || 1
    const vh = window.innerHeight || 1
    if (box.width <= 0 || box.height <= 0) return {}
    return {
      x: Math.max(0, Math.min(1, box.left / vw)),
      y: Math.max(0, Math.min(1, box.top / vh)),
      w: Math.max(0, Math.min(1, box.width / vw)),
      h: Math.max(0, Math.min(1, box.height / vh)),
    }
  }

  function change(el, text) {
    if (el.type === 'date') {
      const m = /^(\d{1,2})\/(\d{1,2})\/(\d{4})$/.exec(String(text).trim())
      if (m) text = m[3] + '-' + m[1].padStart(2, '0') + '-' + m[2].padStart(2, '0')
    }
    el.focus({ preventScroll: true })
    const last = text ? text.slice(-1) : 'Backspace'
    el.dispatchEvent(new KeyboardEvent('keydown', { key: last, bubbles: true, cancelable: true }))
    let owner = Object.getPrototypeOf(el)
    while (!Object.hasOwn(owner, 'value')) owner = Object.getPrototypeOf(owner)
    Object.getOwnPropertyDescriptor(owner, 'value').set.call(el, text)
    el.dispatchEvent(new InputEvent('input', { bubbles: true, composed: true, inputType: 'insertText', data: text }))
    el.dispatchEvent(new KeyboardEvent('keyup', { key: last, bubbles: true, cancelable: true }))
    el.dispatchEvent(new Event('change', { bubbles: true }))
  }

  function edit(el, text) {
    el.focus({ preventScroll: true })
    document.execCommand('selectAll')
    document.execCommand('insertText', false, text)
  }

  function clickTarget(el) {
    if (tag(el) === 'input' && (el.type === 'checkbox' || el.type === 'radio') && el.labels?.length) {
      const b = el.getBoundingClientRect()
      const cs = (el.ownerDocument?.defaultView || window).getComputedStyle(el)
      if (parseFloat(cs.opacity) < 0.05 || b.width <= 2 || b.height <= 2 || cs.pointerEvents === 'none') {
        const sib = el.nextElementSibling
        const list = sib && tag(sib) === 'label' && [...el.labels].includes(sib) ? [sib, ...el.labels] : [...el.labels].reverse()
        const hit = list.find((l) => {
          const lb = l.getBoundingClientRect()
          return lb.width > 0 && lb.height > 0 && (l.ownerDocument?.defaultView || window).getComputedStyle(l).pointerEvents !== 'none'
        })
        if (hit) return hit
      }
    }
    return el
  }

  function scrollIfNeeded(el) {
    const win = el.ownerDocument?.defaultView || window
    const b = el.getBoundingClientRect()
    if (b.top < 0 || b.bottom > win.innerHeight || b.left < 0 || b.right > win.innerWidth) {
      el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' })
    }
  }

  function viewportRect(el) {
    const b = el.getBoundingClientRect()
    let ox = 0
    let oy = 0
    let win = el.ownerDocument?.defaultView
    while (win && win !== window) {
      const frame = win.frameElement
      if (!frame) break
      const fb = frame.getBoundingClientRect()
      ox += fb.left
      oy += fb.top
      win = frame.ownerDocument?.defaultView
    }
    return { left: b.left + ox, top: b.top + oy, width: b.width, height: b.height, ox, oy }
  }

  function hitOk(el, target, doc, cx, cy) {
    let hit = doc.elementFromPoint(cx, cy)
    while (hit && hit.shadowRoot) {
      const inner = hit.shadowRoot.elementFromPoint(cx, cy)
      if (!inner || inner === hit) break
      hit = inner
    }
    if (!hit) return false
    if (target.contains(hit) || el.contains(hit)) return true
    return [...(el.labels || [])].some((l) => l.contains(hit))
  }

  function markGone() {
    window.stategraph.gone = true
    window.stategraph.goneAt = Date.now()
    window.stategraph.goneURL = location.href
  }

  function navTarget(el) {
    const link = el.closest?.('a[href]')
    if (link && link.target === '_blank') link.target = '_self'
    const href = link ? attr(link, 'href').trim() : ''
    const mayNav = Boolean(link && href && !href.startsWith('#') && !/^javascript:/i.test(href) && !link.hasAttribute('download'))
    const form = el.closest?.('form')
    const isSubmit = Boolean(form && (tag(el) === 'button' ? el.type !== 'button' && el.type !== 'reset' : el.type === 'submit' || el.type === 'image'))
    return { mayNav, form, isSubmit }
  }

  function click(el, kind) {
    const box = el.getBoundingClientRect()
    const btn = kind === 'right_click' ? 2 : 0
    const detail = kind === 'double_click' ? 2 : 1
    const mouse = { bubbles: true, cancelable: true, composed: true, view: window, clientX: box.left + box.width / 2, clientY: box.top + box.height / 2, button: btn, detail }
    const pointer = { ...mouse, pointerId: 1, pointerType: 'mouse', isPrimary: true }
    el.dispatchEvent(new PointerEvent('pointerover', pointer))
    el.dispatchEvent(new MouseEvent('mouseover', mouse))
    el.dispatchEvent(new PointerEvent('pointerdown', { ...pointer, buttons: btn === 2 ? 2 : 1 }))
    el.dispatchEvent(new MouseEvent('mousedown', { ...mouse, buttons: btn === 2 ? 2 : 1 }))
    el.dispatchEvent(new PointerEvent('pointerup', pointer))
    el.dispatchEvent(new MouseEvent('mouseup', mouse))
    if (kind === 'right_click') el.dispatchEvent(new MouseEvent('contextmenu', mouse))
    else if (kind === 'double_click') el.dispatchEvent(new MouseEvent('dblclick', mouse))
    else {
      const { mayNav, form } = navTarget(el)
      let nav = false
      const onEvent = (e) => { if (!e.defaultPrevented) nav = true }
      if (mayNav) window.addEventListener('click', onEvent)
      if (form) window.addEventListener('submit', onEvent)
      el.click()
      if (mayNav) window.removeEventListener('click', onEvent)
      if (form) window.removeEventListener('submit', onEvent)
      if (nav) markGone()
    }
  }

  function drag(el, to) {
    const a = el.getBoundingClientRect()
    const b = to.getBoundingClientRect()
    const dt = new DataTransfer()
    el.dispatchEvent(new DragEvent('dragstart', { bubbles: true, cancelable: true, dataTransfer: dt, clientX: a.left + a.width / 2, clientY: a.top + a.height / 2 }))
    to.dispatchEvent(new DragEvent('dragover', { bubbles: true, cancelable: true, dataTransfer: dt, clientX: b.left + b.width / 2, clientY: b.top + b.height / 2 }))
    to.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: dt, clientX: b.left + b.width / 2, clientY: b.top + b.height / 2 }))
    el.dispatchEvent(new DragEvent('dragend', { bubbles: true, dataTransfer: dt }))
  }

  const siteHost = (h) => h.toLowerCase().split('.').slice(-2).join('.')

  function sameSite(raw) {
    if (!raw) return true
    try {
      const u = new URL(String(raw), location.href)
      return u.hostname === location.hostname || siteHost(u.hostname) === siteHost(location.hostname)
    } catch {
      return true
    }
  }

  function track(request, mut) {
    const settle = () => {
      window.stategraph.pending.delete(request)
      window.stategraph.changed = Date.now()
    }
    window.stategraph.pending.set(request, { at: Date.now(), mut: Boolean(mut) })
    request.then(settle, settle)
    return request
  }

  try {
    if (!window.stategraph?.pending) {
      window.stategraph = Object.assign({ pending: new Map(), left: 0 }, window.stategraph || {})
      const dialog = (message, reply) => {
        window.stategraph.dialog = norm(String(message))
        return reply
      }
      window.alert = (message) => dialog(message)
      window.confirm = (message) => dialog(message, true)
      window.prompt = (message, fallback) => dialog(message, fallback || '')
      const origFetch = window.fetch
      if (origFetch) {
        window.fetch = (...args) => {
          const req = origFetch.apply(window, args)
          const url = typeof args[0] === 'string' ? args[0] : (args[0]?.url ?? args[0])
          const m = String(args[1]?.method || args[0]?.method || 'GET').toUpperCase()
          return sameSite(url) ? track(req, m !== 'GET' && m !== 'HEAD') : req
        }
      }
      const origOpen = XMLHttpRequest.prototype.open
      const origSend = XMLHttpRequest.prototype.send
      XMLHttpRequest.prototype.open = function (m, u, ...rest) {
        this.__sg = { u, m: String(m || 'GET').toUpperCase() }
        return origOpen.call(this, m, u, ...rest)
      }
      XMLHttpRequest.prototype.send = function (...args) {
        if (!this.__sg || sameSite(this.__sg.u)) {
          const mut = Boolean(this.__sg && this.__sg.m !== 'GET' && this.__sg.m !== 'HEAD')
          track(new Promise((done) => this.addEventListener('loadend', done, { once: true })), mut)
        }
        return origSend.apply(this, args)
      }
      window.navigation?.addEventListener('navigate', (event) => {
        window.stategraph.leaving = !event.destination.sameDocument && !event.downloadRequest
        if (window.stategraph.leaving) window.stategraph.left = Date.now()
      })
      window.navigation?.addEventListener('navigatesuccess', () => {
        if (window.stategraph.leaving) window.stategraph.left = 0
      })
    }
    if (op === 'boot') return '{}'
    if (op === 'observe') {
      if (!document.documentElement) return JSON.stringify({ ready: false })
      const rendered = (el) => {
        if (!el || el.closest('[aria-hidden="true"],[inert]')) return false
        if (!el.checkVisibility({ visibilityProperty: true })) return false
        const b = el.getBoundingClientRect()
        return b.width > 0 && b.height > 0 && (b.right + window.scrollX) > 0 && (b.bottom + window.scrollY) > 0
      }
      const visibleControl = (el) => {
        if (rendered(el)) return true
        if (tag(el) === 'input' && (el.type === 'radio' || el.type === 'checkbox') && !el.closest('[aria-hidden="true"],[inert]')) {
          const target = clickTarget(el)
          if (target !== el && rendered(target)) return true
          const lbl = labelOf(el)
          if (lbl && rendered(lbl)) return true
          if (el.checked && el.parentElement && tag(el.parentElement) !== 'body' && rendered(el.parentElement)) return true
        }
        return false
      }
      const visibleModal = (el) => {
        if (!rendered(el) || !el.checkVisibility({ visibilityProperty: true, opacityProperty: true })) return false
        if ((el.ownerDocument?.defaultView || window).getComputedStyle(el).pointerEvents === 'none') return false
        const b = el.getBoundingClientRect()
        return b.left < window.innerWidth && b.top < window.innerHeight && b.right > 0 && b.bottom > 0
      }
      const modal = [...document.querySelectorAll('[aria-modal=true],dialog:modal')].filter(visibleModal).pop()
      const scope = modal || document.documentElement
      const elements = []
      const texts = [scope.innerText || '']
      const rowTexts = new Map()
      const rowText = (node) => {
        if (!rowTexts.has(node)) rowTexts.set(node, norm(node.innerText || node.textContent).slice(0, 901))
        return rowTexts.get(node)
      }
      const sameClass = (a, b) => {
        if (a.className === b.className) return true
        const sa = [...a.classList]
        if (!sa.length || !b.classList.length) return false
        const shared = sa.filter((k) => b.classList.contains(k)).length
        return shared * 2 >= Math.max(sa.length, b.classList.length)
      }
      const rowContext = (el) => {
        const cand = el.closest('tr,[role=row]') || el.closest('li,[role=listitem],article')
        let row = cand && rowText(cand).length <= 900 ? cand : null
        if (!row && !el.closest('header,footer,nav')) {
          const elTxt = rowText(el)
          let single = null
          for (let cur = el.parentElement, depth = 0; depth < 10 && cur && !/^(body|html|main|header|footer|nav|form)$/.test(tag(cur)); depth++, cur = cur.parentElement) {
            const parent = cur.parentElement
            if (!parent) break
            const txt = rowText(cur)
            if (txt.length > 900) break
            if (txt.length < 20) continue
            const twins = [...parent.children].filter((c) => c.tagName === cur.tagName && sameClass(cur, c)).length
            if (twins >= (cur.classList.length ? 2 : 3)) {
              row = cur
              break
            }
            if (!single && txt.length > elTxt.length + 10 && cur.querySelector('a[href],h1,h2,h3,h4,h5,img') && !cur.querySelector('main,header,footer,nav') && cur.querySelectorAll('button,a[href]').length <= 8) {
              single = cur
            }
          }
          row = row || single
        }
        return row ? rowText(row).slice(0, 240) : ''
      }
      const collect = (root, prefix, offX, offY) => {
        const seen = new Set()
        const pushEl = (el) => {
          if (seen.has(el) || !visibleControl(el)) return
          seen.add(el)
          let box = bounds(el)
          if (!box.w && tag(el) === 'input' && (el.type === 'radio' || el.type === 'checkbox')) {
            const target = clickTarget(el)
            const proxy = target !== el ? target : (labelOf(el) || el.parentElement)
            if (proxy) box = bounds(proxy)
          }
          if (box.w && (offX || offY)) {
            box.x = Math.max(0, Math.min(1, box.x + offX))
            box.y = Math.max(0, Math.min(1, box.y + offY))
          }
          const lbl = label(el)
          const item = {
            role: role(el),
            label: lbl,
            locator: prefix + locate(el, root),
            value: value(el),
            actions: actions(el),
            bounds: box,
          }
          const href = compactHref(el, lbl)
          if (href) item.href = href
          const ctx = rowContext(el)
          if (ctx) item.context = ctx
          elements.push(item)
        }
        for (const el of root.querySelectorAll(actionable)) pushEl(el)
        const scanPtrs = elements.length < 20
        for (const host of root.querySelectorAll('*')) {
          if (scanPtrs && !seen.has(host) && !(tag(host) === 'label' && host.control && seen.has(host.control)) && host.childElementCount <= 3 && !host.querySelector(actionable) && !host.closest(actionable) && rendered(host)) {
            const win = host.ownerDocument?.defaultView || window
            if (win.getComputedStyle(host).cursor === 'pointer' && (!host.parentElement || !seen.has(host.parentElement))) {
              pushEl(host)
            }
          }
          if (host.shadowRoot) collect(host.shadowRoot, prefix + locate(host, root) + ' >>> ', offX, offY)
          if (tag(host) === 'iframe' && rendered(host)) {
            try {
              const doc = host.contentDocument
              if (doc && doc.body) {
                const fb = bounds(host)
                if (doc.body.innerText) texts.push(doc.body.innerText)
                collect(doc, prefix + locate(host, root) + ' >> ', offX + (fb.x || 0), offY + (fb.y || 0))
              }
            } catch {}
          }
        }
      }
      collect(scope, '', 0, 0)
      if (window.stategraph.dialog) elements.push({ role: 'dialog', label: window.stategraph.dialog.slice(0, 120), locator: 'html', value: '', actions: ['click'] })
      const listing = JSON.stringify([location.href, document.title, elements.map((e) => [e.role, e.label, e.locator, e.value])])
      const now = Date.now()
      const actedAt = window.stategraph.acted || 0
      const pendingVals = [...window.stategraph.pending.values()]
      const waiting = pendingVals.some((v) => v.at >= actedAt && now - v.at < 450) || now - window.stategraph.left < 10000
      const complete = document.readyState === 'complete'
      const loaded = complete || (document.readyState === 'interactive' && elements.length >= 10)
      const idle = location.href !== 'about:blank' && complete && !waiting
      if (!idle || listing !== window.stategraph.listing) {
        window.stategraph.listing = listing
        window.stategraph.changed = now
      }
      const shown = texts.join('\n')
      if (shown !== window.stategraph.shown) window.stategraph.moved = now
      window.stategraph.shown = shown
      const still = now - window.stategraph.changed
      const force = input === '0' || (input !== 'loaded' && Number(input) <= 0)
      const loadedOnly = input === 'loaded'
      const quietMs = loadedOnly ? 0 : Number(input)
      if (window.stategraph.gone && (force || (window.stategraph.goneURL && location.href !== window.stategraph.goneURL) || now - (window.stategraph.goneAt || 0) > 2500)) {
        window.stategraph.gone = false
      }
      const ready = force || (!window.stategraph.gone && (loadedOnly ? (location.href !== 'about:blank' && loaded) : (still >= quietMs && (now - window.stategraph.moved >= quietMs || still >= 250))))
      const text = ready ? shown.split('\n').map((line) => norm(line).slice(0, 200)).filter(Boolean).slice(0, 600) : []
      const busy = pendingVals.some((v) => v.at >= actedAt && now - v.at < 4500)
      const mutating = pendingVals.some((v) => v.mut && v.at >= actedAt && now - v.at < 5000)
      const scrollY = Math.round(window.scrollY || document.documentElement.scrollTop || 0)
      const scrollH = Math.round(Math.max(document.documentElement.scrollHeight || 0, document.body?.scrollHeight || 0))
      const viewportH = Math.round(window.innerHeight || document.documentElement.clientHeight || 0)
      const vw = window.innerWidth || 1
      const vh = window.innerHeight || 1
      const canvas = ready && elements.length < 10 && [...scope.querySelectorAll('canvas')].some((c) => {
        if (!rendered(c)) return false
        const b = c.getBoundingClientRect()
        const w = Math.max(0, Math.min(b.right, vw) - Math.max(b.left, 0))
        const h = Math.max(0, Math.min(b.bottom, vh) - Math.max(b.top, 0))
        return w * h >= 0.35 * vw * vh
      })
      return JSON.stringify({
        ready,
        busy,
        mutating,
        overlay: Boolean(modal || window.stategraph.dialog),
        canvas,
        app: location.hostname.replace(/^www\./, '') || 'safari',
        url: location.href,
        title: document.title,
        status: performance.getEntriesByType('navigation')[0]?.responseStatus || 0,
        scroll_y: scrollY,
        scroll_h: scrollH,
        viewport_h: viewportH,
        elements: ready ? elements : [],
        text,
      })
    }
    if (op !== 'observe' && op !== 'verify_toggle' && op !== 'commit_type') window.stategraph.clearArm?.()
    if (op === 'open') {
      if (!/^https?:\/\//i.test(input)) return JSON.stringify({ error: 'not a web address ' + input })
      markGone()
      location.href = input
      return '{}'
    }
    if (op === 'hotkey') {
      window.stategraph.changed = window.stategraph.acted = Date.now()
      window.stategraph.dialog = ''
      const target = document.activeElement || document.body
      const key = /^(enter|return)$/i.test(input) ? 'Enter' : input
      const codes = { Enter: 13, Escape: 27, Tab: 9, Backspace: 8, ArrowDown: 40, ArrowUp: 38 }
      const kc = codes[key] || 0
      const opts = { key, code: key, keyCode: kc, which: kc, bubbles: true, cancelable: true }
      const okDown = target.dispatchEvent(new KeyboardEvent('keydown', opts))
      target.dispatchEvent(new KeyboardEvent('keypress', opts))
      target.dispatchEvent(new KeyboardEvent('keyup', opts))
      if (key === 'Enter' && okDown) {
        const form = target.form || target.closest?.('form')
        if (form) {
          let nav = false
          const onSubmit = (e) => { if (!e.defaultPrevented) nav = true }
          window.addEventListener('submit', onSubmit)
          if (form.requestSubmit) form.requestSubmit()
          else form.submit()
          window.removeEventListener('submit', onSubmit)
          if (nav) markGone()
        }
      }
      return '{}'
    }
    if (op === 'scroll' && !locator) {
      window.scrollBy(0, Number(input) || 400)
      return '{}'
    }
    if (op === 'locate_point') {
      const el = resolve(locator)
      if (!el) return JSON.stringify({ error: 'no element matches ' + locator })
      window.stategraph.changed = window.stategraph.acted = Date.now()
      window.stategraph.dialog = ''
      const target = clickTarget(el)
      scrollIfNeeded(target)
      let r = viewportRect(target)
      if (r.width <= 0 || r.height <= 0) return JSON.stringify({ ok: false })
      let cx = r.left - r.ox + r.width / 2
      let cy = r.top - r.oy + r.height / 2
      if (!hitOk(el, target, target.ownerDocument || document, cx, cy)) {
        target.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' })
        r = viewportRect(target)
        cx = r.left - r.ox + r.width / 2
        cy = r.top - r.oy + r.height / 2
        if (!hitOk(el, target, target.ownerDocument || document, cx, cy)) return JSON.stringify({ ok: false })
      }
      if (input !== 'right_click') {
        const { mayNav, form, isSubmit } = navTarget(target)
        const listenClick = mayNav || isSubmit
        if (listenClick || form) {
          const onClick = (e) => {
            if (e.defaultPrevented) window.stategraph.clearArm?.()
            else markGone()
          }
          const onSubmit = (e) => {
            if (e.defaultPrevented) {
              if (!mayNav) window.stategraph.gone = false
            } else markGone()
          }
          if (listenClick) window.addEventListener('click', onClick, { once: true })
          if (form) window.addEventListener('submit', onSubmit, { once: true })
          window.stategraph.clearArm = () => {
            if (listenClick) window.removeEventListener('click', onClick)
            if (form) window.removeEventListener('submit', onSubmit)
            window.stategraph.clearArm = null
          }
        }
      }
      const checkable = tag(el) === 'input' && (el.type === 'checkbox' || el.type === 'radio')
      return JSON.stringify({ ok: true, x: r.left + r.width / 2, y: r.top + r.height / 2, checkable, checked: checkable && Boolean(el.checked) })
    }
    if (op === 'verify_toggle') {
      const el = resolve(locator)
      if (el && !el.disabled && el.type === 'checkbox' && String(Boolean(el.checked)) === input) el.click()
      else if (el && !el.disabled && el.type === 'radio' && input === 'false' && !el.checked) el.click()
      return '{}'
    }
    const activeTarget = () => {
      let cur = document.activeElement
      while (cur && cur.shadowRoot?.activeElement) cur = cur.shadowRoot.activeElement
      return cur && cur !== document.body && cur !== document.documentElement ? cur : null
    }
    if (op === 'commit_type') {
      const cur = activeTarget()
      const el = (cur && /^(input|textarea)$/.test(tag(cur)) ? cur : null) || (locator ? resolve(locator) : cur)
      if (el) {
        el.dispatchEvent(new Event('input', { bubbles: true, composed: true }))
        el.dispatchEvent(new Event('change', { bubbles: true }))
      }
      return '{}'
    }
    if (op === 'prep_key') {
      window.stategraph.changed = window.stategraph.acted = Date.now()
      window.stategraph.dialog = ''
      if (/^(enter|return)$/i.test(input)) {
        const form = document.activeElement?.form || document.activeElement?.closest?.('form')
        if (form) {
          const onSubmit = (e) => { if (!e.defaultPrevented) markGone() }
          window.addEventListener('submit', onSubmit, { once: true })
          window.stategraph.clearArm = () => {
            window.removeEventListener('submit', onSubmit)
            window.stategraph.clearArm = null
          }
        }
      }
      return '{}'
    }
    if (op === 'prep_type') {
      const el = locator ? resolve(locator) : activeTarget()
      if (!el) {
        if (!locator) {
          window.stategraph.changed = window.stategraph.acted = Date.now()
          window.stategraph.dialog = ''
          return JSON.stringify({ ok: true, has_val: false })
        }
        return JSON.stringify({ error: 'no element matches ' + locator })
      }
      if (el.readOnly) return JSON.stringify({ error: 'element is readonly' })
      if (el.isContentEditable) return JSON.stringify({ ok: false })
      if (!/^(input|textarea)$/.test(tag(el))) {
        if (!locator) {
          window.stategraph.changed = window.stategraph.acted = Date.now()
          window.stategraph.dialog = ''
          return JSON.stringify({ ok: true, has_val: false })
        }
        return JSON.stringify({ ok: false })
      }
      if (/^(date|time|datetime-local|month|week|color|range)$/.test(el.type)) {
        return JSON.stringify({ ok: false })
      }
      window.stategraph.changed = window.stategraph.acted = Date.now()
      window.stategraph.dialog = ''
      if (input === 'select') {
        const cur = activeTarget()
        const t = cur && /^(input|textarea)$/.test(tag(cur)) ? cur : el
        t.focus({ preventScroll: true })
        if (t.select) t.select()
        else document.execCommand('selectAll')
        return JSON.stringify({ ok: true, has_val: String(t.value || '').length > 0 })
      }
      scrollIfNeeded(el)
      const r = locator ? viewportRect(el) : null
      const hit = Boolean(r && r.width > 0 && r.height > 0 && hitOk(el, el, el.ownerDocument || document, r.left - r.ox + r.width / 2, r.top - r.oy + r.height / 2))
      el.focus({ preventScroll: true })
      const hasVal = String(el.value || '').length > 0
      if (hasVal && !hit) {
        if (el.select) el.select()
        else document.execCommand('selectAll')
      }
      return JSON.stringify({ ok: true, has_val: hasVal, x: hit ? r.left + r.width / 2 : 0, y: hit ? r.top + r.height / 2 : 0 })
    }
    const el = locator ? resolve(locator) : (op === 'type' ? activeTarget() : null)
    if (!el) return JSON.stringify({ error: 'no element matches ' + locator })
    window.stategraph.changed = window.stategraph.acted = Date.now()
    window.stategraph.dialog = ''
    scrollIfNeeded(el)
    const low = norm(input).toLowerCase()
    const hash = input.startsWith('opth:') ? input.slice(5) : ''
    const option = op === 'select' && [...(el.options || [])].find((c) => hash ? (fnv(c.textContent) === hash || fnv(c.value) === hash) : (c.value === input || norm(c.textContent) === input || norm(c.textContent).toLowerCase() === low))
    if (op === 'click' || op === 'double_click' || op === 'right_click') click(clickTarget(el), op)
    else if (op === 'type' && el.isContentEditable) edit(el, input)
    else if (op === 'type' && el.readOnly) return JSON.stringify({ error: 'element is readonly' })
    else if (op === 'type') change(el, input)
    else if (op === 'select' && option) change(el, option.value)
    else if (op === 'select') return JSON.stringify({ error: 'no option ' + input })
    else if (op === 'scroll') el.scrollBy(0, Number(input) || 400)
    else if (op === 'drag') {
      const to = resolve(extra)
      if (!to) return JSON.stringify({ error: 'no drop target ' + extra })
      drag(el, to)
    } else return JSON.stringify({ error: 'unknown action ' + op })
    return '{}'
  } catch (error) {
    return JSON.stringify({ error: String(error) })
  }
})
