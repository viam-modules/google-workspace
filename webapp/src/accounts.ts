// Google accounts page: shows every viam:google-workspace:gmail-syncer and
// viam:google-workspace:photos-syncer (with Google Drive sign-in) on the machine and
// signs each one in to Google with its auth_url / auth_code DoCommands.
//
// Google only lets a "Desktop app" OAuth client send the browser back to a
// loopback address. So when this page itself is on localhost (opened on the
// machine, or through an SSH tunnel), it asks Google to come back here and
// finishes by itself. Anywhere else, Google lands on http://127.0.0.1:8085/,
// which won't load, and the page asks for that address to be pasted in.

import "./style.css";
import { cmd, connect, resourceNames } from "./conn";

/* eslint-disable @typescript-eslint/no-explicit-any */
type Any = any;

const SYNCER_MODEL = "viam:google-workspace:gmail-syncer";
const PHOTOS_MODEL = "viam:google-workspace:photos-syncer";
const $ = (id: string): Any => document.getElementById(id);
const pending = (state: string) => "gw-google-auth-" + state;

function el(tag: string, cls?: string, text?: string): Any {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

// isLoopback is true when Google may redirect straight back to this page.
function isLoopback(): boolean {
  return location.protocol === "http:" && ["localhost", "127.0.0.1", "[::1]"].includes(location.hostname);
}

function looksLikeSyncer(r: Any): boolean {
  // Builds before the model field had token_file (no token) or gmail_messages_total (syncing).
  // A photos-syncer without an OAuth client (inbox only) has no token_file and nothing to sign in.
  if (r?.model === PHOTOS_MODEL) return "token_file" in r;
  return !!r && (r.model === SYNCER_MODEL || "token_file" in r || "gmail_messages_total" in r);
}

let syncers: string[] = [];
const statuses = new Map<string, Any>();
const open = new Set<string>(); // syncers waiting for a pasted redirect URL

async function findSyncers(): Promise<string[]> {
  const q = new URLSearchParams(location.search);
  if (q.get("syncers")) return q.get("syncers")!.split(",").filter(Boolean);
  const names = (await resourceNames())
    .filter((n) => n.type === "component" && n.subtype === "generic")
    .map((n) => n.name);
  const found = await Promise.all(
    names.map(async (n) => {
      try {
        const r = await cmd(n, { command: "status" }, 30000);
        if (!looksLikeSyncer(r)) return "";
        statuses.set(n, r);
        return n;
      } catch {
        return "";
      }
    })
  );
  return found.filter(Boolean).sort();
}

async function refresh() {
  await Promise.all(
    syncers.map(async (n) => {
      try {
        statuses.set(n, await cmd(n, { command: "status" }, 30000));
      } catch (e: Any) {
        statuses.set(n, { error: e.message || String(e) });
      }
    })
  );
  render();
}

const fmt = (v: Any) => (typeof v === "number" ? v.toLocaleString() : String(v));

function render() {
  const list = $("list");
  if (!syncers.length) {
    list.replaceChildren(el("p", "muted", `No ${SYNCER_MODEL} or ${PHOTOS_MODEL} components on this machine.`));
    return;
  }
  list.replaceChildren(...syncers.map(card));
}

function card(name: string): Any {
  const s = statuses.get(name) || {};
  const c = el("section", "card");
  const head = el("div", "head");
  const title = el("div", "grow");
  const kind = s.model === PHOTOS_MODEL ? "Google Photos (Takeout in Drive)" : "Gmail";
  title.append(el("strong", "", s.account || name), el("div", "muted", (s.account ? name : "No Google account yet") + " · " + kind));
  const needs = s.needs_auth === true || s.phase === "needs_auth" || /invalid_grant/.test(s.last_error || "");
  const badge = s.error
    ? el("span", "badge bad", "Unreachable")
    : needs
      ? el("span", "badge bad", "Needs sign-in")
      : el("span", "badge ok", s.phase || "OK");
  head.append(title, badge);
  c.append(head);

  const facts: string[] = [];
  if (s.stored_photos !== undefined) facts.push(`${fmt(s.stored_photos)} photos and videos stored`);
  if (s.current_archive) facts.push(`${s.phase} ${s.current_archive}`);
  if (s.stored_messages !== undefined) facts.push(`${fmt(s.stored_messages)} messages stored`);
  if (s.gmail_messages_total) facts.push(`${fmt(s.gmail_messages_total)} in Gmail`);
  if (s.backfill_eta_hours) facts.push(`about ${Math.ceil(s.backfill_eta_hours)} h left`);
  if (s.last_sync_at) facts.push("last sync " + new Date(s.last_sync_at).toLocaleString([], { dateStyle: "medium", timeStyle: "short" }));
  if (facts.length) c.append(el("div", "muted", facts.join(" · ")));
  const exp = expiry(s, needs);
  if (exp) c.append(exp);
  const err = s.error || s.last_error;
  if (err) c.append(el("div", "err", err));

  const actions = el("div", "actions");
  const signIn = el("button", needs ? "primary" : "", needs ? "Sign in with Google" : "Sign in again");
  signIn.onclick = () => startAuth(name, signIn);
  actions.append(signIn);
  if (!needs && !s.error) {
    const sync = el("button", "", "Sync now");
    sync.onclick = async () => {
      sync.disabled = true;
      try {
        await cmd(name, { command: "sync_now" });
      } catch (e: Any) {
        alertIn(c, e.message || String(e));
      }
      setTimeout(refresh, 1500);
    };
    actions.append(sync);
  }
  c.append(actions);
  if (open.has(name)) c.append(pastePanel(name));
  return c;
}

const DAY = 24 * 3600 * 1000;
const when = (d: Date) => d.toLocaleString([], { dateStyle: "medium", timeStyle: "short" });

// expiry says when the current Google sign-in stops working, from the
// syncer's auth_expires_at (7 days after sign-in while the OAuth app is in
// Testing mode). It warns when that is less than two days away.
function expiry(s: Any, needs: boolean): Any {
  if (s.error || needs || s.phase === "needs_auth") return null;
  if (!s.auth_expires_at) {
    return s.signed_in_at
      ? el("div", "muted", "Signed in " + when(new Date(s.signed_in_at)) + " · doesn't expire")
      : el("div", "muted", "Sign-in expiry unknown (signed in before it was tracked; sign in again to track it)");
  }
  const at = new Date(s.auth_expires_at);
  const left = at.getTime() - Date.now();
  if (left <= 0) return el("div", "err", "Sign-in expired " + when(at));
  const days = left / DAY;
  const rel = days >= 1 ? `in ${Math.floor(days)} day${days >= 2 ? "s" : ""}` : `in ${Math.max(1, Math.round(left / 3600000))} h`;
  return el("div", days < 2 ? "warn" : "muted", `Sign-in expires ${when(at)} (${rel})`);
}

function alertIn(card: Any, msg: string) {
  card.querySelector(".err.flash")?.remove();
  card.append(el("div", "err flash", msg));
}

async function startAuth(name: string, btn: Any) {
  btn.disabled = true;
  if (isLoopback()) {
    // Google comes back to this very page with ?code=&state=.
    try {
      const redirect = location.origin + location.pathname;
      const r = await cmd(name, { command: "auth_url", redirect_url: redirect });
      sessionStorage.setItem(pending(r.state), name);
      location.assign(r.url);
    } catch (e: Any) {
      btn.disabled = false;
      alertIn(btn.closest(".card"), e.message || String(e));
    }
    return;
  }
  // Open the tab inside the click so popup blockers allow it, then point it at Google.
  const tab = window.open("about:blank", "_blank");
  try {
    const r = await cmd(name, { command: "auth_url" });
    if (tab) tab.location.href = r.url;
    else window.open(r.url, "_blank");
    open.add(name);
    render();
    (document.querySelector(`[data-paste="${CSS.escape(name)}"]`) as Any)?.focus();
  } catch (e: Any) {
    tab?.close();
    btn.disabled = false;
    alertIn(btn.closest(".card"), e.message || String(e));
  }
}

function pastePanel(name: string): Any {
  const p = el("div", "paste");
  p.append(
    el("p", "", "Approve access in the Google tab. Google then sends that tab to a page at http://127.0.0.1:8085/ that won't load. That's expected: copy its whole address from the address bar and paste it here."),
  );
  const row = el("div", "row");
  const input = el("input");
  input.type = "text";
  input.placeholder = "http://127.0.0.1:8085/?state=…&code=…";
  input.dataset.paste = name;
  const go = el("button", "primary", "Finish sign-in");
  const cancel = el("button", "", "Cancel");
  const status = el("div", "muted");
  const finish = async () => {
    const v = input.value.trim();
    if (!v) return;
    go.disabled = input.disabled = true;
    status.textContent = "Signing in…";
    try {
      await cmd(name, { command: "auth_code", code: v }, 60000);
      open.delete(name);
      await refresh();
    } catch (e: Any) {
      go.disabled = input.disabled = false;
      status.className = "err";
      status.textContent = e.message || String(e);
    }
  };
  go.onclick = finish;
  input.onkeydown = (e: KeyboardEvent) => e.key === "Enter" && finish();
  // A pasted redirect URL is all that's needed, so finish right away.
  input.addEventListener("paste", () => setTimeout(() => /[?&]code=/.test(input.value) && finish(), 0));
  cancel.onclick = () => {
    open.delete(name);
    render();
  };
  row.append(input, go, cancel);
  p.append(row, status);
  return p;
}

// finishRedirect completes a loopback sign-in when Google sends the browser
// back here with ?code=&state= (or ?error=).
async function finishRedirect(): Promise<string> {
  const q = new URLSearchParams(location.search);
  const state = q.get("state");
  if (!state || (!q.get("code") && !q.get("error"))) return "";
  const name = sessionStorage.getItem(pending(state));
  const url = location.href;
  history.replaceState(null, "", location.pathname);
  if (!name) return "That sign-in link was already used or started in another tab. Click Sign in again.";
  sessionStorage.removeItem(pending(state));
  try {
    await cmd(name, { command: "auth_code", code: url }, 60000);
    return `Signed in ${name}. Syncing has started.`;
  } catch (e: Any) {
    return `Signing in ${name} failed: ${e.message || e}`;
  }
}

async function init() {
  $("note").textContent = isLoopback()
    ? "Sign-in comes back to this page and finishes by itself."
    : "Tip: open this page as http://localhost:8887/ (on the machine, or through an SSH tunnel such as ssh -L 8887:localhost:8887 <machine>) and sign-in finishes by itself, with nothing to paste.";
  await connect();
  const done = await finishRedirect();
  if (done) $("note").textContent = done;
  syncers = await findSyncers();
  await refresh();
  setInterval(() => {
    if (!open.size && !document.hidden) refresh();
  }, 15000);
}

$("refresh").onclick = refresh;
init().catch((e: Any) => $("list").replaceChildren(el("p", "err", "Could not load: " + (e.message || e))));
