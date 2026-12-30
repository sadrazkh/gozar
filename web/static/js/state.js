// What the whole panel knows about the session and the server.
import { api } from './api.js';
import { setZone, offerLang } from './i18n.js';

export const state = { me: null, settings: null };

export async function loadSession() {
  state.me = await api.me();
  offerLang(state.me.default_lang);
  useSettings(await api.settings());
}

export function useSettings(s) {
  state.settings = s;
  setZone(s.timezone);
}

/** After something that may have completed a first-run step. */
export async function refreshMe() {
  state.me = await api.me();
}

export const setupDone = () => Object.values(state.me.setup).every(Boolean);
