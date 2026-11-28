import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

if (process.platform !== 'darwin') {
  console.log('Morde Speech is macOS-only; skipping the native helper build.');
  process.exit(0);
}

const script = fileURLToPath(new URL('../mac/speech-helper/build.sh', import.meta.url));
const architectures = process.env.MORDE_SPEECH_ARCHS ?? (process.arch === 'x64' ? 'x86_64' : 'arm64');
const result = spawnSync('/bin/bash', [script], {
  stdio: 'inherit',
  env: { ...process.env, ARCHS: architectures },
});
if (result.error) throw result.error;
if (result.status !== 0) process.exit(result.status ?? 1);
