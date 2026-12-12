// What the production matrix may touch. Kept apart from prod-matrix.ts so a
// test can check it without running the matrix (alignment §7).
export type Tenant = 'arca' | 'omni';

// The private smoke room per company: created by `beszel megamind smoke-room
// <owner-email>` (deploy/hubs/upgrade.sh step `smoke`), followed only by its
// owner. The matrix never opens Tasks or posts in a team room.
export const SMOKE_ROOM = 'megamind-smoke';
// Synthetic repository mapped to the smoke room; never fetched or pushed.
export const SMOKE_REPO = 'https://github.com/megamind-smoke/smoke.git';
// The only person the matrix may address.
export const PERSON = '@gabriel';

export const companies: Record<Tenant, { folder: string; room: string; repo: string }> = {
  arca: { folder: 'arca-projects', room: SMOKE_ROOM, repo: SMOKE_REPO },
  omni: { folder: 'omni-megamind', room: SMOKE_ROOM, repo: SMOKE_REPO },
};
