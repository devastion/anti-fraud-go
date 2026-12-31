import { copyFile, mkdir, rm } from 'node:fs/promises';
import { dirname, join } from 'node:path';

const root = join(import.meta.dirname, '../..');
const content = join(import.meta.dirname, '../content');
const viewer = join(content, 'public/benchmarks');

const copies = [
  ...['ADR.md', 'ARCHITECTURE.md', 'BENCHMARK.md', 'TESTING.md'].map((file) => [
    join(root, file),
    join(content, file),
  ]),
  ...['index.html', 'style.css', 'viewer.js', 'runs/index.js'].map((file) => [
    join(root, 'benchmarks', file),
    join(viewer, file),
  ]),
];

await rm(viewer, { recursive: true, force: true });
for (const [source, target] of copies) {
  await mkdir(dirname(target), { recursive: true });
  await copyFile(source, target);
}
