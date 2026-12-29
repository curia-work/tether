import { beforeAll, describe, expect, it } from "vitest";
import { env } from "cloudflare:workers";
import { createExecutionContext, waitOnExecutionContext } from "cloudflare:test";
import workerEntry from "../src/index";
import { pkceS256Challenge, randomBase64Url } from "../src/crypto";
import type { TetherEnv } from "../src/env";
import {
  PROTOCOL_VERSION,
  type DeviceCodeResponse,
  type DeviceTokenResponse,
  type HelloAckFrame,
  type HelloFrame,
} from "../src/protocol";
import { setupTestDb, withMockedFetch } from "./helpers";

const CANONICAL_ORIGIN = "https://tether.curia.work";
const LEGACY_ORIGIN = "https://tether.kfd.me";

function makeCanonicalEnv(overrides: Partial<TetherEnv> = {}): TetherEnv {
  return {
    ...(env as TetherEnv),
    GATEWAY_PUBLIC_URL: CANONICAL_ORIGIN,
    ...overrides,
  };
}

async function workerFetch(
  input: string | Request,
  init: RequestInit | undefined,
  customEnv: TetherEnv,
): Promise<Response> {
  const ctx = createExecutionContext();
  const req = input instanceof Request ? input : new Request(input, init);
  const res = await workerEntry.fetch(req, customEnv, ctx);
  await waitOnExecutionContext(ctx);
  return res;
}

class CanonicalCookieJar {
  private readonly cookies = new Map<string, string>();

  absorb(response: Response): void {
    const rawCookies = response.headers.getSetCookie?.() ?? [];
    for (const raw of rawCookies) {
      const [pair, ...attrs] = raw.split(";").map((s) => s.trim());
      const eq = pair.indexOf("=");
      if (eq <= 0) continue;
      const name = pair.slice(0, eq);
      const value = pair.slice(eq + 1);
      const maxAgeAttr = attrs.find((a) => a.toLowerCase().startsWith("max-age="));
      if (maxAgeAttr && Number.parseInt(maxAgeAttr.split("=")[1] ?? "", 10) <= 0) {
        this.cookies.delete(name);
      } else {
        this.cookies.set(name, value);
      }
    }
  }

  header(): string {
    return Array.from(this.cookies.entries())
      .map(([k, v]) => `${k}=${v}`)
      .join("; ");
  }

  get(name: string): string | undefined {
    const val = this.cookies.get(name);
    return val !== undefined ? decodeURIComponent(val) : undefined;
  }

  async fetch(
    urlOrPath: string,
    customEnv: TetherEnv,
    init: RequestInit = {},
  ): Promise<Response> {
    const url = urlOrPath.startsWith("http") ? urlOrPath : `${CANONICAL_ORIGIN}${urlOrPath}`;
    const headers = new Headers(init.headers);
    const cookieHeader = this.header();
    if (cookieHeader) {
      headers.set("Cookie", cookieHeader);
    }
    const res = await workerFetch(url, { ...init, headers }, customEnv);
    this.absorb(res);
    return res;
  }
}

async function signInCanonicalGoogle(
  jar: CanonicalCookieJar,
  customEnv: TetherEnv,
  user: { sub: string; email: string; name: string },
): Promise<void> {
  const startRes = await jar.fetch("/auth/google", customEnv);
  expect(startRes.status).toBe(302);
  const upstreamState = new URL(startRes.headers.get("Location")!).searchParams.get("state")!;
  const cbRes = await withMockedFetch(
    (url) => {
      if (url === "https://oauth2.googleapis.com/token") {
        return Response.json({ access_token: `gtok-${user.sub}` });
      }
      if (url === "https://openidconnect.googleapis.com/v1/userinfo") {
        return Response.json({ ...user, email_verified: true });
      }
      return null;
    },
    () =>
      jar.fetch(
        `/oauth/callback/google?code=mock-code&state=${encodeURIComponent(upstreamState)}`,
        customEnv,
      ),
  );
  expect(cbRes.status).toBe(302);
}

async function completeCanonicalOAuthFlow(customEnv: TetherEnv): Promise<{
  accessToken: string;
  refreshToken: string;
  clientId: string;
}> {
  const redirectUri = "https://gemini.google.com/oauth/callback";
  const regRes = await workerFetch(
    `${CANONICAL_ORIGIN}/oauth/register`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        client_name: "Gemini Multi-Domain Client",
        redirect_uris: [redirectUri],
        grant_types: ["authorization_code", "refresh_token"],
        response_types: ["code"],
        token_endpoint_auth_method: "none",
      }),
    },
    customEnv,
  );
  expect(regRes.status).toBe(201);
  const client = (await regRes.json()) as { client_id: string };

  const codeVerifier = randomBase64Url(32);
  const codeChallenge = await pkceS256Challenge(codeVerifier);
  const jar = new CanonicalCookieJar();

  const authUrl = new URL(`${CANONICAL_ORIGIN}/authorize`);
  authUrl.searchParams.set("response_type", "code");
  authUrl.searchParams.set("client_id", client.client_id);
  authUrl.searchParams.set("redirect_uri", redirectUri);
  authUrl.searchParams.set("scope", "mcp:tools");
  authUrl.searchParams.set("state", "multi-domain-oauth-state-123");
  authUrl.searchParams.set("code_challenge", codeChallenge);
  authUrl.searchParams.set("code_challenge_method", "S256");

  const authPageRes = await jar.fetch(authUrl.toString(), customEnv);
  expect(authPageRes.status).toBe(200);
  const authHtml = await authPageRes.text();
  const txnMatch = /href="\/auth\/google\?txn=([^"]+)"/.exec(authHtml);
  expect(txnMatch).not.toBeNull();
  const txnId = decodeURIComponent(txnMatch![1]);

  const startRes = await jar.fetch(`/auth/google?txn=${encodeURIComponent(txnId)}`, customEnv);
  expect(startRes.status).toBe(302);
  const upstreamState = new URL(startRes.headers.get("Location")!).searchParams.get("state")!;

  const cbRes = await withMockedFetch(
    (url) => {
      if (url === "https://oauth2.googleapis.com/token") {
        return Response.json({ access_token: "gtok-multi-domain" });
      }
      if (url === "https://openidconnect.googleapis.com/v1/userinfo") {
        return Response.json({
          sub: "multi-domain-user",
          email: "md@curia.work",
          name: "Multi Domain",
          email_verified: true,
        });
      }
      return null;
    },
    () =>
      jar.fetch(
        `/oauth/callback/google?code=g-code&state=${encodeURIComponent(upstreamState)}`,
        customEnv,
      ),
  );
  expect(cbRes.status).toBe(302);

  const consentRes = await jar.fetch(cbRes.headers.get("Location")!, customEnv);
  expect(consentRes.status).toBe(200);
  const consentHtml = await consentRes.text();
  const csrfMatch = /name="csrf_token"\s+value="([^"]+)"/.exec(consentHtml);
  expect(csrfMatch).not.toBeNull();

  const approveRes = await jar.fetch("/authorize", customEnv, {
    method: "POST",
    headers: {
      "Content-Type": "application/x-www-form-urlencoded",
      Origin: CANONICAL_ORIGIN,
    },
    body: new URLSearchParams({
      txn_id: txnId,
      csrf_token: csrfMatch![1],
      decision: "approve",
    }).toString(),
  });
  expect(approveRes.status).toBe(302);
  const authCode = new URL(approveRes.headers.get("Location")!).searchParams.get("code")!;

  const tokenRes = await workerFetch(
    `${CANONICAL_ORIGIN}/oauth/token`,
    {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "authorization_code",
        code: authCode,
        client_id: client.client_id,
        redirect_uri: redirectUri,
        code_verifier: codeVerifier,
      }).toString(),
    },
    customEnv,
  );
  expect(tokenRes.status).toBe(200);
  const tokenJson = (await tokenRes.json()) as {
    access_token: string;
    refresh_token: string;
  };
  return {
    accessToken: tokenJson.access_token,
    refreshToken: tokenJson.refresh_token,
    clientId: client.client_id,
  };
}

beforeAll(async () => {
  await setupTestDb();
});

describe("Multi-domain transition (tether.kfd.me -> tether.curia.work)", () => {
  it("redirects GET and HEAD browser and OAuth entry points from legacy domain with 308 while preserving query parameters", async () => {
    const customEnv = makeCanonicalEnv();
    const routes = [
      "/",
      "/login?next=%2Fdashboard",
      "/releases",
      "/releases/",
      "/privacy",
      "/terms",
      "/dashboard",
      "/dashboard/guide",
      "/dashboard/settings?tab=reviewer",
      "/device?code=ABCD-EFGH",
      "/approvals",
      "/approvals/apr-123?from=chat",
      "/authorize?response_type=code&client_id=cid&state=oauth-state-8k",
      "/authorize/consent?txn=txn-xyz",
      "/auth/google?next=%2Fdevice%3Fcode%3DABCD-EFGH",
      "/auth/github?txn=txn-xyz",
      "/oauth/login/google?next=%2Fdashboard",
      "/oauth/callback/google?code=g-code&state=upstream-state-1",
      "/auth/google/callback?code=g-code&state=upstream-state-2",
      "/oauth/callback/github?code=gh-code&state=upstream-state-3",
    ];

    for (const pathWithQuery of routes) {
      for (const method of ["GET", "HEAD"] as const) {
        const res = await workerFetch(
          `${LEGACY_ORIGIN}${pathWithQuery}`,
          { method },
          customEnv,
        );
        expect(res.status, `${method} ${pathWithQuery}`).toBe(308);
        expect(res.headers.get("Location"), `${method} ${pathWithQuery}`).toBe(
          `${CANONICAL_ORIGIN}${pathWithQuery}`,
        );
        expect(res.headers.get("Set-Cookie")).toBeNull();
      }
    }
  });

  it("redirects legacy /.well-known OAuth metadata to canonical origin and keeps RFC 9728 resource & authorization_servers strictly consistent", async () => {
    const customEnv = makeCanonicalEnv();
    const clientOrigin = "https://gemini.google.com";

    // Legacy domain metadata endpoints redirect 308 to canonical origin (with CORS headers when Origin is sent)
    for (const path of [
      "/.well-known/oauth-protected-resource",
      "/.well-known/oauth-protected-resource/mcp",
      "/.well-known/oauth-authorization-server",
    ]) {
      const legacyRes = await workerFetch(
        `${LEGACY_ORIGIN}${path}`,
        { method: "GET", headers: { Origin: clientOrigin } },
        customEnv,
      );
      expect(legacyRes.status, `GET ${LEGACY_ORIGIN}${path}`).toBe(308);
      expect(legacyRes.headers.get("Location")).toBe(`${CANONICAL_ORIGIN}${path}`);
      expect(legacyRes.headers.get("Access-Control-Allow-Origin")).toBe(clientOrigin);
      expect(legacyRes.headers.get("Vary")).toContain("Origin");

      // OPTIONS preflight on legacy domain returns 204 (never redirects preflight)
      const optRes = await workerFetch(
        `${LEGACY_ORIGIN}${path}`,
        { method: "OPTIONS", headers: { Origin: clientOrigin } },
        customEnv,
      );
      expect(optRes.status, `OPTIONS ${LEGACY_ORIGIN}${path}`).toBe(204);
      expect(optRes.headers.get("Access-Control-Allow-Origin")).toBe(clientOrigin);
    }

    // Following the redirects to the canonical origin returns strictly consistent RFC 9728 & RFC 8414 metadata
    const prRoot = await workerFetch(
      `${CANONICAL_ORIGIN}/.well-known/oauth-protected-resource`,
      undefined,
      customEnv,
    );
    expect(prRoot.status).toBe(200);
    const prRootJson = (await prRoot.json()) as {
      resource: string;
      authorization_servers: string[];
      scopes_supported: string[];
    };
    expect(prRootJson.resource).toBe(`${CANONICAL_ORIGIN}/mcp`);
    expect(prRootJson.authorization_servers).toEqual([CANONICAL_ORIGIN]);
    expect(prRootJson.scopes_supported).toContain("mcp:tools");

    const prMcp = await workerFetch(
      `${CANONICAL_ORIGIN}/.well-known/oauth-protected-resource/mcp`,
      undefined,
      customEnv,
    );
    expect(prMcp.status).toBe(200);
    expect(await prMcp.json()).toEqual(prRootJson);

    const asMeta = await workerFetch(
      `${CANONICAL_ORIGIN}/.well-known/oauth-authorization-server`,
      undefined,
      customEnv,
    );
    expect(asMeta.status).toBe(200);
    const asJson = (await asMeta.json()) as {
      issuer: string;
      authorization_endpoint: string;
      token_endpoint: string;
      registration_endpoint: string;
      protected_resources: string[];
    };
    expect(asJson.issuer).toBe(CANONICAL_ORIGIN);
    expect(asJson.authorization_endpoint).toBe(`${CANONICAL_ORIGIN}/authorize`);
    expect(asJson.token_endpoint).toBe(`${CANONICAL_ORIGIN}/oauth/token`);
    expect(asJson.registration_endpoint).toBe(`${CANONICAL_ORIGIN}/oauth/register`);
    expect(asJson.protected_resources).toEqual([`${CANONICAL_ORIGIN}/mcp`]);
  });

  it("keeps legacy Agent & script endpoints passing through directly while guiding migration to canonical origin", async () => {
    const customEnv = makeCanonicalEnv();

    // 1. GET /health
    const healthRes = await workerFetch(`${LEGACY_ORIGIN}/health`, undefined, customEnv);
    expect(healthRes.status).toBe(200);
    expect(await healthRes.json<{ ok: boolean }>()).toMatchObject({ ok: true });

    // 2. GET and HEAD /install.sh
    const installRes = await workerFetch(`${LEGACY_ORIGIN}/install.sh`, undefined, customEnv);
    expect(installRes.status).toBe(200);
    const scriptBody = await installRes.text();
    expect(scriptBody).toContain("curia-work/tether");

    const headInstallRes = await workerFetch(
      `${LEGACY_ORIGIN}/install.sh`,
      { method: "HEAD" },
      customEnv,
    );
    expect(headInstallRes.status).toBe(200);

    // 3. POST /api/device/code on legacy domain passes through and returns canonical verification_uri
    const codeRes = await workerFetch(
      `${LEGACY_ORIGIN}/api/device/code`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          device_name: "legacy-agent-box",
          os: "linux",
          arch: "amd64",
          agent_version: "0.2.0",
        }),
      },
      customEnv,
    );
    expect(codeRes.status).toBe(200);
    const codeBody = (await codeRes.json()) as DeviceCodeResponse;
    expect(codeBody.verification_uri).toBe(`${CANONICAL_ORIGIN}/device`);
    expect(codeBody.verification_uri_complete).toBe(
      `${CANONICAL_ORIGIN}/device?code=${encodeURIComponent(codeBody.user_code)}`,
    );

    // Approve device on canonical origin as signed-in user
    const jar = new CanonicalCookieJar();
    await signInCanonicalGoogle(jar, customEnv, {
      sub: "legacy-agent-owner",
      email: "owner@curia.work",
      name: "Legacy Owner",
    });
    const approveRes = await jar.fetch("/device", customEnv, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Accept: "application/json",
        Origin: CANONICAL_ORIGIN,
        "X-CSRF-Token": jar.get("tether_csrf")!,
      },
      body: JSON.stringify({
        user_code: codeBody.user_code,
        decision: "approve",
        device_name: "legacy-agent-box",
      }),
    });
    expect(approveRes.status).toBe(200);

    // 4. POST /api/device/token on legacy domain passes through and returns canonical gateway_url
    const tokenRes = await workerFetch(
      `${LEGACY_ORIGIN}/api/device/token`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ device_code: codeBody.device_code }),
      },
      customEnv,
    );
    expect(tokenRes.status).toBe(200);
    const deviceCreds = (await tokenRes.json()) as DeviceTokenResponse;
    expect(deviceCreds.gateway_url).toBe(CANONICAL_ORIGIN);
    expect(deviceCreds.device_token).toBeTruthy();

    // 5. GET /agent/connect WebSocket upgrade passes through directly on legacy domain
    const wsRes = await workerFetch(
      `${LEGACY_ORIGIN}/agent/connect`,
      {
        headers: {
          Upgrade: "websocket",
          Authorization: `Bearer ${deviceCreds.device_token}`,
          "X-Tether-Protocol": "1",
        },
      },
      customEnv,
    );
    expect(wsRes.status).toBe(101);
    expect(wsRes.webSocket).toBeDefined();
    const ws = wsRes.webSocket!;
    ws.accept();

    const ackPromise = new Promise<HelloAckFrame>((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error("timed out waiting for hello_ack")), 3000);
      ws.addEventListener("message", (evt) => {
        clearTimeout(timer);
        resolve(JSON.parse(String(evt.data)) as HelloAckFrame);
      });
    });
    const hello: HelloFrame = {
      type: "hello",
      protocol_version: PROTOCOL_VERSION,
      name: "legacy-agent-box",
      os: "linux",
      arch: "amd64",
      root_dir: "/home/dev/work",
      agent_version: "0.2.0",
      capabilities: ["read"],
    };
    ws.send(JSON.stringify(hello));
    const ack = await ackPromise;
    expect(ack.type).toBe("hello_ack");
    ws.close(1000, "done");
  });

  it("preserves issued Bearer token passthrough on legacy POST /mcp and refresh on POST /oauth/token", async () => {
    const customEnv = makeCanonicalEnv();
    const oauth = await completeCanonicalOAuthFlow(customEnv);

    // 1. Unauthenticated POST /mcp on legacy domain returns 401 pointing to canonical resource_metadata
    const unauthRes = await workerFetch(
      `${LEGACY_ORIGIN}/mcp`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "ping" }),
      },
      customEnv,
    );
    expect(unauthRes.status).toBe(401);
    expect(unauthRes.headers.get("WWW-Authenticate")).toContain(
      `resource_metadata="${CANONICAL_ORIGIN}/.well-known/oauth-protected-resource/mcp"`,
    );

    // 2. Authenticated POST /mcp on legacy domain passes through cleanly
    const pingRes = await workerFetch(
      `${LEGACY_ORIGIN}/mcp`,
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${oauth.accessToken}`,
        },
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "ping" }),
      },
      customEnv,
    );
    expect(pingRes.status).toBe(200);
    expect(await pingRes.json()).toEqual({ jsonrpc: "2.0", id: 1, result: {} });

    // 3. Refresh token grant on legacy POST /oauth/token passes through and issues a working token
    const refreshRes = await workerFetch(
      `${LEGACY_ORIGIN}/oauth/token`,
      {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({
          grant_type: "refresh_token",
          refresh_token: oauth.refreshToken,
          client_id: oauth.clientId,
        }).toString(),
      },
      customEnv,
    );
    expect(refreshRes.status).toBe(200);
    const refreshed = (await refreshRes.json()) as { access_token: string };
    expect(refreshed.access_token).toBeTruthy();

    const ping2Res = await workerFetch(
      `${LEGACY_ORIGIN}/mcp`,
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${refreshed.access_token}`,
        },
        body: JSON.stringify({ jsonrpc: "2.0", id: 2, method: "ping" }),
      },
      customEnv,
    );
    expect(ping2Res.status).toBe(200);
    expect(await ping2Res.json()).toEqual({ jsonrpc: "2.0", id: 2, result: {} });
  });

  it("does not redirect loopback or DEV_MODE requests even when GATEWAY_PUBLIC_URL is set", async () => {
    const prodEnv = makeCanonicalEnv();
    const loopbackRes = await workerFetch("http://127.0.0.1:8787/", undefined, prodEnv);
    expect(loopbackRes.status).toBe(200);

    const devEnv = makeCanonicalEnv({ DEV_MODE: "true" });
    const devRes = await workerFetch(`${LEGACY_ORIGIN}/`, undefined, devEnv);
    expect(devRes.status).toBe(200);
  });
});
