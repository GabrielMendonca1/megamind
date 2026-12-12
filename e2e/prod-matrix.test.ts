// Guards what the production matrix touches (alignment §7): only the private
// smoke room of each company, and no person other than @gabriel.
import { expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { companies, PERSON, SMOKE_REPO, SMOKE_ROOM } from './prod-matrix-config';

const source = readFileSync(join(import.meta.dir, 'prod-matrix.ts'), 'utf8');

test('every company uses only the private smoke room and its synthetic repo', () => {
  expect(SMOKE_ROOM).toBe('megamind-smoke');
  for (const c of Object.values(companies)) expect(c).toMatchObject({ room: SMOKE_ROOM, repo: SMOKE_REPO });
  expect(source).not.toMatch(/arca-tech-ltda\/arca|omni-ogtech\/bloko|'bloko'|room: 'arca'/);
});

test('rooms come only from the company config', () => {
  // room:/board ids are C.room or `${tenant}:${C.room}`; never a literal.
  const rooms = [...source.matchAll(/\b(?:room|project_id):\s*(`[^`]*`|'[^']*'|[^,})\s]+)/g)].map(m => m[1].trim());
  expect(rooms.length).toBeGreaterThan(0);
  for (const r of rooms) expect(['C.room', '`${tenant}:${C.room}`']).toContain(r);
  const boards = [...source.matchAll(/view: 'board', id: (`[^`]*`|'[^']*'|[^,})\s]+)/g)].map(m => m[1].trim());
  for (const b of boards) expect(['C.room', '`${tenant}:${C.room}`']).toContain(b);
});

test('the only person addressed is @gabriel', () => {
  expect(PERSON).toBe('@gabriel');
  expect(source).not.toMatch(/to:\s*['"`][@#]/);
  expect(source).not.toMatch(/['"`]@(?!gabriel\b)[a-z0-9][a-z0-9_-]*['"`]/i);
});
