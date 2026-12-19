// Connection to the machine the accounts page is served for.

import * as VIAM from "@viamrobotics/sdk";

/* eslint-disable @typescript-eslint/no-explicit-any */
type Any = any;

export function getCookie(name: string): string | undefined {
  for (const part of document.cookie.split(";")) {
    const i = part.indexOf("=");
    if (i > 0 && part.slice(0, i).trim() === name) return decodeURIComponent(part.slice(i + 1).trim());
  }
  return undefined;
}

// Credentials come, in order, from the URL (?host=&api-key=&authEntity=, for
// development), from the cookies the viam:google-workspace:accounts component sets from its
// machine's environment, or from the per-machine cookie a Viam application
// gets at /machine/<id>/.
function getHostAndCredentials(): [string, VIAM.Credential] | null {
  const q = new URLSearchParams(location.search);
  let host = q.get("host") || "";
  let key = q.get("api-key") || "";
  let entity = q.get("authEntity") || "";
  if (!host) {
    host = getCookie("host") || "";
    key = getCookie("api-key") || "";
    entity = getCookie("api-key-id") || "";
  }
  if (!host) {
    const parts = location.pathname.split("/");
    const machineId = parts[1] === "machine" ? parts[2] : "";
    const raw = machineId ? getCookie(machineId) : undefined;
    if (raw) {
      try {
        const x = JSON.parse(raw);
        host = x.hostname;
        entity = x.id;
        key = x.key;
      } catch (e) {
        console.warn("unparseable machine credentials cookie", e);
      }
    }
  }
  if (!host) return null;
  if (!key) {
    // Only a direct (http://…) address can be dialed without a key: a local
    // viam-server with no auth, for development.
    return /^https?:\/\//.test(host) ? [host, undefined as Any] : null;
  }
  return [host, { type: "api-key", payload: key, authEntity: entity }];
}

let robot: VIAM.RobotClient | null = null;
const clients = new Map<string, VIAM.GenericComponentClient>();

export async function connect(): Promise<VIAM.RobotClient> {
  const hc = getHostAndCredentials();
  if (!hc) throw new Error("No machine credentials. Open this page from the viam:google-workspace:accounts component or the Viam app, or add ?host=&api-key=&authEntity= to the URL.");
  const [host, credentials] = hc;
  robot = /^https?:\/\//.test(host)
    ? // createRobotClient insists on a WebRTC peer, so dial gRPC directly.
      await new VIAM.RobotClient().dial({ host, credentials, noReconnect: true } as Any)
    : await VIAM.createRobotClient({
        host,
        credentials,
        signalingAddress: "https://app.viam.com:443",
        reconnectMaxAttempts: 20,
        reconnectMaxWait: 5000,
      });
  return robot;
}

function client(name: string): VIAM.GenericComponentClient {
  let c = clients.get(name);
  if (!c) {
    c = new VIAM.GenericComponentClient(robot!, name);
    clients.set(name, c);
  }
  return c;
}

// cmd runs one DoCommand verb on a generic component.
export async function cmd(name: string, command: Record<string, VIAM.JsonValue>, timeoutMs?: number): Promise<Any> {
  return client(name).doCommand(VIAM.Struct.fromJson(command), timeoutMs ? { timeoutMs } : undefined);
}

// resourceNames lists the machine's resources (after connect).
export async function resourceNames(): Promise<Any[]> {
  return robot!.resourceNames();
}

