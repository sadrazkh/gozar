// The theme follows the system until the user picks the other one. Picking the
// system's own theme again returns to following it.

const KEY = 'gozar.theme';
const dark = matchMedia('(prefers-color-scheme: dark)');

export const theme = () => document.documentElement.dataset.theme;

export function toggleTheme() {
  const next = theme() === 'dark' ? 'light' : 'dark';
  const system = dark.matches ? 'dark' : 'light';
  try {
    if (next === system) localStorage.removeItem(KEY);
    else localStorage.setItem(KEY, next);
  } catch { /* private mode: lasts for this page only */ }
  document.documentElement.dataset.theme = next;
}
