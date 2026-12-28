import { api } from './api.js';

const bytes = value => Uint8Array.from(atob(value.replaceAll('-', '+').replaceAll('_', '/')), c => c.charCodeAt(0));
const encode = value => btoa(String.fromCharCode(...new Uint8Array(value))).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
export const supportsKeys = () => Boolean(globalThis.isSecureContext && globalThis.PublicKeyCredential && navigator.credentials?.get);
export const canEnroll = () => supportsKeys() && Boolean(navigator.credentials.create &&
  globalThis.AuthenticatorAttestationResponse?.prototype.getPublicKey && AuthenticatorAttestationResponse.prototype.getAuthenticatorData);
export const cancelled = err => ['NotAllowedError', 'AbortError'].includes(err?.name);

export async function useKey({ purpose = 'login', options, conditional = false, signal, label = '' } = {}) {
  const create = purpose === 'create';
  const prompt = options || await api.keyOptions(purpose, { signal });
  signal?.throwIfAborted();
  const ids = prompt.ids.map(id => ({ type: 'public-key', id: bytes(id) }));
  const common = { challenge: bytes(prompt.challenge), timeout: 300000 };
  const key = create ? await navigator.credentials.create({ signal, publicKey: {
    ...common, rp: { id: prompt.rpId, name: 'Oliver ACCTS' },
    user: { ...prompt.user, id: bytes(prompt.user.id) },
    pubKeyCredParams: [-7, -257].map(alg => ({ type: 'public-key', alg })),
    attestation: 'none', excludeCredentials: ids,
    authenticatorSelection: { residentKey: 'required', requireResidentKey: true, userVerification: 'required' },
  } }) : await navigator.credentials.get({ signal, ...(conditional && { mediation: 'conditional' }),
    publicKey: { ...common, rpId: prompt.rpId, userVerification: 'required', ...(ids.length && { allowCredentials: ids }) } });
  signal?.throwIfAborted();
  const r = key.response;
  const data = { attempt: prompt.attempt, id: encode(key.rawId), type: key.type, clientData: encode(r.clientDataJSON),
    authenticatorData: encode(create ? r.getAuthenticatorData() : r.authenticatorData) };
  if (create) {
    data.publicKey = encode(r.getPublicKey());
    data.label = label;
  } else {
    data.signature = encode(r.signature);
    if (r.userHandle) data.userHandle = encode(r.userHandle);
  }
  return api.finishKey(purpose, data, { signal });
}
