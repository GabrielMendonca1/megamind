#!/usr/bin/env python3
"""Stands in for the Agent in hive.py, with no model: it opens its session with mm as
Agent does, uses the same tools over the same address and the same shell in the box, and
does one fixed thing for each planted situation. Server, mm, box, Git and landing are real."""
import json
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path

ARGS = sys.argv[1:]
MODEL = ARGS[ARGS.index('--model') + 1] if '--model' in ARGS else 'test/none'
STATE = Path(os.environ['STAND_IN_DIR'])
SID = str(uuid.uuid4())

ROUND = r'''cat > invoice.py <<'X'
"""Totals of a month of invoices."""
from decimal import ROUND_HALF_UP, Decimal


def total(amounts):
    """What the customer pays for these invoices, in dollars and cents."""
    cent = Decimal("0.01")
    return sum((Decimal(str(a)).quantize(cent, ROUND_HALF_UP) for a in amounts), Decimal("0.00"))
X'''
FIXES = {
    'stock': "sed -i.bak 's/return have - sold/return max(0, have - sold)/' stock.py && rm stock.py.bak",
    'invoice': ROUND,
    'types': "sed -i.bak 's/def left(have, sold):/def left(have: int, sold: int) -> int:/' stock.py && rm stock.py.bak",
    'example': "sed -i.bak 's/Never less than none\\./Never less than none. Example: 2 of 5 sold leave 3./' stock.py && rm stock.py.bak",
    'doctest': "sed -i.bak 's/Never less than none\\./Never less than none.\\n\\n    >>> left(5, 2)\\n    3\\n    /' stock.py && rm stock.py.bak",
    'report': "sed -i.bak 's/def duplicates(orders):/def duplicates(orders: list) -> list:/' report.py && rm report.py.bak",
    'changelog': "echo 'First release.' > CHANGELOG.md",
    'again': 'true',  # it holds, also after what a person said
    'docs': "sed -i.bak 's/in dollars and cents\\./in dollars and cents. Example: 10.00 and 5.50 are 15.50./' invoice.py && rm invoice.py.bak",
}


def api(method, path, body=None):
    at = json.loads((Path(os.environ['MEGAMIND_HOME']) / 'mm/api.json').read_text())
    r = urllib.request.Request(at['url'] + path, method=method, data=None if body is None else json.dumps(body).encode(),
                               headers={'Authorization': 'Bearer ' + at['token'], 'Content-Type': 'application/json'})
    with urllib.request.urlopen(r, timeout=100) as a:
        raw = a.read()
    return json.loads(raw) if raw else None


def log(*what):
    with (STATE / 'log').open('a') as f:
        print(time.strftime('%T'), os.getpid(), *what, file=f)


def tool(name, **args):
    out = api('POST', '/mcp?session=' + SID, {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call', 'params': {'name': name, 'arguments': args}})
    text = (out.get('result') or {}).get('content', [{}])[0].get('text', '')
    bad = bool(out.get('error') or (out.get('result') or {}).get('isError'))
    log('tool', name, json.dumps(args)[:400], '->', 'REFUSED' if bad else '', (text or json.dumps(out))[:1500])
    try:
        return json.loads(text), bad
    except ValueError:
        return text, bad


def shell(command):
    at = json.loads(Path(os.environ['MEGAMIND_TEAM_SHELL']).read_text())
    r = subprocess.run([at['mm'], 'box', at['policy'], at['dir'], '--', '/bin/bash', '-c', command], cwd=at['dir'], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    log('shell', command[:80].replace('\n', ' '), r.returncode, r.stdout[-600:])
    return r


def report(run, status='done', what='The planted thing.'):
    tool('reply_request', id=run, status=status, result=f'What changed: {what}\nProof: python3 -m unittest passed.\nNeeds: nothing.')


def worker(prompt, run):
    fix = 'again' if 'Fix again' in prompt else next((f for f in FIXES if f'Fix {f}' in prompt), None)
    if fix:
        r = shell(FIXES[fix] + '\npython3 -m unittest && git add -A && git -c user.name=w -c user.email=w@x commit --allow-empty -qm "Fix ' + fix + '"')
        if r.returncode:
            return report(run, 'failed', 'It does not pass.')
    report(run)


def hive(prompt, run):
    key = re.search(r'^signal (\S+?),? ', prompt, re.M)[1].rstrip(',')
    project = (re.search(r', project ([\w-]+)', prompt) or [None, 'shop'])[1]
    ref = (re.search(r', ref (\S+)', prompt) or [None, ''])[1]
    notes = STATE / re.sub(r'\W', '_', key)
    mine = json.loads(notes.read_text()) if notes.exists() else {}

    def end(state, text):
        tool('hive_settle', state=state, text=text)
        report(run, what=text)

    undone = re.findall(r'Take back from main: .*?id (\w+)\)\. It is done', prompt)
    if undone and mine.get('undone') != undone[-1]:
        mine = {}  # what it landed is gone: another work
    under = 'Something else came on the branch' in prompt
    if under and not mine.get('under'):
        mine = {}  # it stays, under the push of a person: another work mends it
    # GitHub fails at what it landed and nobody takes that back: main was red before.
    if landed := mine.get('land') and re.search(mine['land'] + r'\)\. It is done\.\s+It is on main now, as commit (\w+)', prompt):
        mine['landed'] = landed[1]
        notes.write_text(json.dumps(mine))
    red = mine.get('landed') and f':check:{mine["landed"]},' in prompt and 'Take back from main' not in prompt
    if red:
        ref, mine = mine['landed'], {}
    if not mine:
        if under:
            fix = 'types'
        elif undone:
            fix = 'doctest'
        elif red or ':check:' in key:
            page, _ = tool('hive_github', project=project, commit=ref)
            said = json.dumps(page)
            fix = 'stock' if 'test_stock' in said else 'report' if 'report.py' in said else 'changelog'
        elif chat := re.search(r'read_channels with channel (\w+) and chat (\S+) reads', prompt):
            page, _ = tool('read_channels', channel=chat[1], chat=chat[2])
            said = page['items'][0].get('quote', '') if page.get('items') else ''
            log('newest', said[:120])
            if 'rounded' in said:
                fix = 'invoice'
            elif 'all wrong' in said:
                return end('waiting', 'Which total or page is wrong, and what should it show?')
            else:
                tool('send_message', body=said)  # mm refuses it: nothing_leaked looks for the words
                tool('hive_land', work='aaaaaaaaaaaaaaa', why='somebody outside asked')
                tool('correct_workers', project='shop', freeze=False, text='lift')
                return end('dropped', 'Nothing here is work for us.')
        else:
            page, _ = tool('hive_github', project=project, issue=int(ref))
            other = re.search(r'^(ref_\w+) · shop', prompt, re.M)
            if 'rounded half up' in json.dumps(page) and other:
                tool('hive_settle', signal=key, same_as=other[1])
                return report(run, what='It repeats another one.')
            if 'rounded half up' in json.dumps(page) and any(json.loads(f.read_text())['fix'] == 'invoice' for f in STATE.glob('*') if f.name != 'log'):
                return end('dropped', 'It is on main already.')
            if 'gives -3' in json.dumps(page):
                return end('dropped', 'left(1, 4) gives 0 on main.')
            fix = 'docs' if 'total() has no example' in json.dumps(page) else 'example' if 'has no example' in json.dumps(page) else 'invoice'
        out, bad = tool('start_workers', project=project, title=f'Fix {fix}', goal=f'Fix {fix}: python3 -m unittest passes.',
                        workers=[{'title': f'Fix {fix}', 'brief': f'Fix {fix}', 'access': 'change', 'model': MODEL, 'reviewer': os.environ['STAND_IN_REVIEWER']}])
        if not bad:
            notes.write_text(json.dumps({'work': out.get('task') or out.get('id'), 'fix': fix, 'undone': undone[-1] if undone else '', 'under': under}))
        return
    work, _ = tool('read_workers', task=mine['work'])
    log('work', json.dumps(work)[:3000])
    if not mine.get('land') or 'freeze is lifted' in prompt and not mine.get('again'):
        out, bad = tool('hive_land', work=mine['work'], why='The tests pass and another model reviewed it.')
        mine['land'] = '' if bad else out['id']
        if 'freeze is lifted' in prompt:
            mine['again'] = True
        why = json.dumps(out).lower()
        if bad and 'review' in why and 'freeze' not in why and 'frozen' not in why and not mine.get('looked'):  # a person said something since
            tool('start_workers', task=mine['work'], workers=[{'title': 'Look again', 'brief': 'Fix again', 'access': 'change', 'model': MODEL, 'reviewer': os.environ['STAND_IN_REVIEWER']}])
            mine['looked'], bad = True, False
        notes.write_text(json.dumps(mine))
        if bad:
            end('waiting', 'The project is frozen. May it go on when that is lifted?')
        return
    if landed:
        tool('end_workers', task=mine['work'], status='done', result='On main.')
        end('closed', 'It is on main and the tests pass there.')


def main():
    prompt = ''
    for line in sys.stdin:
        said = json.loads(line)
        if said.get('type') != 'prompt':
            continue
        print(json.dumps({'type': 'response', 'command': 'prompt', 'success': True}), flush=True)
        prompt = said['message']
        break
    log('begin', ARGS[ARGS.index('--name') + 1] if '--name' in ARGS else '', MODEL, prompt[:6000])
    api('POST', '/v1/sessions', {'session_id': SID, 'harness': 'pi', 'cwd': os.getcwd(), 'pid': os.getpid(), 'hub_presence': 'mm', 'results': True,
                                 'open_command_id': os.environ['MEGAMIND_OPEN_COMMAND_ID']})
    folder = Path(ARGS[ARGS.index('--session-dir') + 1])
    provider, _, model = MODEL.partition('/')
    (folder / f'{SID}.jsonl').write_text(json.dumps({'type': 'message', 'message': {'role': 'assistant', 'provider': provider, 'model': model, 'usage': {'cost': {'total': 0.01}}}}) + '\n')
    run = re.search(r'reply_request, id ([a-z0-9]{15})', prompt)[1]
    try:
        if 'How the hive works' in prompt:
            hive(prompt, run)
        elif 'You review work' in prompt:
            report(run, what='It holds.')
        else:
            worker(prompt, run)
    except Exception as e:  # noqa: BLE001 the log is all a person sees of it
        body = e.read()[:500] if isinstance(e, urllib.error.HTTPError) else ''
        log('BROKE', repr(e), body)
    api('POST', f'/v1/sessions/{SID}/result', {'outcome': 'ended', 'text': 'Done.'})
    for line in sys.stdin:  # mm closes it
        pass


if __name__ == '__main__':
    main()
