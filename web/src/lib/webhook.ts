export async function signWebhookPayload(secret: string, rawBody: string, unixSeconds?: number): Promise<string> {
  const ts = unixSeconds ?? Math.floor(Date.now() / 1000);
  const enc = new TextEncoder();
  const key = await crypto.subtle.importKey(
    'raw',
    enc.encode(secret),
    { name: 'HMAC', hash: 'SHA-256' },
    false,
    ['sign']
  );
  const msg = `${ts}.${rawBody}`;
  const sigBuf = await crypto.subtle.sign('HMAC', key, enc.encode(msg));
  const hex = Array.from(new Uint8Array(sigBuf))
    .map((b) => b.toString(16).padStart(2, '0'))
    .join('');
  return `t=${ts},v1=${hex}`;
}
