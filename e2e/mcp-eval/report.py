"""Markdown report from two run.py results: before (baseline) and after (v8).

  python3 e2e/mcp-eval/report.py base.json v8.json [--title T] > report.md
"""
import argparse
import json


def tokens(n):
    return (n + 3) // 4


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('before')
    ap.add_argument('after')
    ap.add_argument('--title', default='MCP eval')
    ap.add_argument('--note', action='append', default=[])
    args = ap.parse_args()
    before, after = json.load(open(args.before)), json.load(open(args.after))
    out = [f'# {args.title}', '']
    for note in args.note:
        out.append(note)
    if args.note:
        out.append('')
    out += [
        f"- Before: {before['surface']} (protocol {before['protocol']}), {len(before['tools'])} tools listed, tools/list {tokens(before['tools_list_bytes'])} tokens model-facing.",
        f"- After: {after['surface']} (protocol {after['protocol']}), {len(after['tools'])} tools listed, tools/list {tokens(after['tools_list_bytes'])} tokens model-facing.",
        '- Tokens are bytes / 4. "I/O" is the tool-call arguments plus the text the model reads back. "Context" is tools/list carried on every model turn (calls + 1).',
        '',
        '| Task | Pass before | Pass after | Calls before | Calls after | Errors before | Errors after | I/O tokens before | I/O tokens after | Total tokens before | Total tokens after |',
        '|---|---|---|---|---|---|---|---|---|---|---|',
    ]
    sums = {k: 0 for k in ('cb', 'ca', 'ib', 'ia', 'tb', 'ta')}
    passes = [0, 0]
    for task in sorted(before['tasks']):
        b, a = before['tasks'][task], after['tasks'][task]
        io_b, io_a = tokens(b['bytes_in'] + b['bytes_out']), tokens(a['bytes_in'] + a['bytes_out'])
        tot_b, tot_a = io_b + tokens(b['context_bytes']), io_a + tokens(a['context_bytes'])
        sums['cb'] += b['calls']
        sums['ca'] += a['calls']
        sums['ib'] += io_b
        sums['ia'] += io_a
        sums['tb'] += tot_b
        sums['ta'] += tot_a
        passes[0] += b['pass']
        passes[1] += a['pass']
        out.append(f"| {task} | {'yes' if b['pass'] else 'no'} | {'yes' if a['pass'] else 'no'} | {b['calls']} | {a['calls']} | {b['errors']} | {a['errors']} | {io_b} | {io_a} | {tot_b} | {tot_a} |")
    out.append(f"| **Total** | {passes[0]}/8 | {passes[1]}/8 | {sums['cb']} | {sums['ca']} | | | {sums['ib']} | {sums['ia']} | {sums['tb']} | {sums['ta']} |")
    ratio = lambda x, y: f'{100 * y / x:.0f}%' if x else 'n/a'
    out += ['',
            f"Calls after/before: {ratio(sums['cb'], sums['ca'])}. I/O tokens after/before: {ratio(sums['ib'], sums['ia'])}. Total tokens after/before: {ratio(sums['tb'], sums['ta'])}.",
            '',
            '## E9 subset (area claims)',
            '',
            f"- Before: `{json.dumps(before.get('E9'))}`",
            f"- After: `{json.dumps({k: v for k, v in (after.get('E9') or {}).items() if k != 'error'})}`",
            '',
            '## Calls per task (after)',
            '']
    for task in sorted(after['tasks']):
        steps = ', '.join(f"{name}{'' if status == 'ok' else ' (' + status + ')'}" for name, _, status, _ in after['tasks'][task]['log'])
        out.append(f'- {task}: {steps}')
    out += ['', '## Calls per task (before)', '']
    for task in sorted(before['tasks']):
        steps = ', '.join(f"{name}{'' if status == 'ok' else ' (' + status + ')'}" for name, _, status, _ in before['tasks'][task]['log'])
        failure = before['tasks'][task].get('failure')
        out.append(f'- {task}: {steps}' + (f' — {failure}' if failure else ''))
    print('\n'.join(out))


if __name__ == '__main__':
    main()
