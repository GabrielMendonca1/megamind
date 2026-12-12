"""MCP eval (plan §6, E1-E8, plus the E9 claim subset) with a scripted MCP client.

Boots the local directory harness (e2e/directory: real control plane and a real
Lumen hub built from --hub-root), enrolls two people, seeds one scenario, and
plays each task the way an agent that knows the surface would: the fewest calls
that reach the pass condition. Fake clients stand in for the other side (an
owner Pi session that answers a delegation, mm that takes an open command and
a Pi that answers its transcript control).

  python3 e2e/mcp-eval/run.py --surface baseline --hub-root /tmp/mx-baseline --out base.json
  python3 e2e/mcp-eval/run.py --surface v8 --out v8.json

Per task it records: pass, tool calls, tool errors (and whether the run
recovered), request and response bytes of the tool calls, the tools/list
bytes the model carries every turn, and wall time. Tokens are bytes / 4.

baseline = the legacy surface on protocol 2025-03-26 with legacy names (the
surface every client had before v8). v8 = protocol 2025-06-18 and the v8 tools.
The client is a device credential acting as the owner in both runs.
"""
import argparse
import contextlib
import json
import os
from pathlib import Path
import sqlite3
import sys
import tempfile
import threading
import time
import uuid

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / 'directory'))
import run as base  # noqa: E402
from run import FOUNDER, P3, require, until  # noqa: E402

SLUG = 'lumen'
STATUS_MD = '\n'.join([
    '## Prioridade atual: Ship the v8 MCP',
    '- [x] contract',
    '- [ ] deploy to Omni (bloq. rollback tag missing on omni)',
    '- [ ] eval report (bloq. waiting for the Lumen run)',
    '## Próxima: Board UI',
    '- [ ] web board',
])
PROJECTS = {'version': 1, 'root_default': '~/Omni', 'projects': [
    {'id': 'mainframe', 'title': 'Mainframe', 'status': 'active', 'repos': [{'url': 'https://github.com/omni-tech/infra.git', 'path': '~/Omni/Infra'}]},
    {'id': 'pi', 'title': 'Assistente Pi', 'repos': [{'url': 'git@github.com:omni-tech/pi.git', 'path': '~/Omni/pi'}]},
]}
DELEGATION_RESULT = 'Login fixed in commit 4f2a9c1; tests green.'
DECISION = 'Decision: the merge queue runs on SQLite WAL, not Postgres.'
FIRST_ANSWER = 'All 42 tests pass on mainframe.'


class MCP:
    """One scripted MCP client: counts calls, errors and bytes per task."""

    def __init__(self, h, token, protocol):
        self.h, self.token, self.protocol = h, token, protocol
        self.c = h.client()
        self.reset()

    def reset(self):
        self.calls = self.errors = self.bytes_in = self.bytes_out = 0
        self.log = []

    def rpc(self, method, params, timeout=70):
        headers = {'MCP-Protocol-Version': self.protocol}
        _, _, body = self.h.hub(self.c, SLUG, 'POST', '/mcp', token=self.token, headers=headers, timeout=timeout,
                                body={'jsonrpc': '2.0', 'id': 1, 'method': method, 'params': params})
        return body

    def tools_list_bytes(self):
        tools = self.rpc('tools/list', {})['result']['tools']
        # What a model carries: name, description and input schema per tool.
        model = [{'name': t['name'], 'description': t.get('description', ''), 'input_schema': t['inputSchema']} for t in tools]
        return len(json.dumps(model, separators=(',', ':'))), [t['name'] for t in tools]

    def call(self, name, args):
        request = {'name': name, 'arguments': args}
        body = self.rpc('tools/call', request)
        self.calls += 1
        self.bytes_in += len(json.dumps(request, separators=(',', ':')))
        if 'error' in body:
            self.errors += 1
            text = json.dumps(body['error'])
            self.bytes_out += len(text)
            self.log.append((name, args, 'rpc-error', text[:300]))
            return None, body['error']
        result = body['result']
        text = result['content'][0]['text']
        self.bytes_out += len(text)
        if result.get('isError'):
            self.errors += 1
            error = json.loads(text)['error']
            self.log.append((name, args, 'error', text[:300]))
            return None, error
        self.log.append((name, args, 'ok', text[:300]))
        data = result.get('structuredContent')
        if data is None:
            data = json.loads(text)
        return (data, text), None


def tool(h, token, name, args):
    """Setup call outside any measurement (legacy names, JSON text)."""
    return h.tool(h.client(), SLUG, token, name, args)


class Eval:
    def __init__(self, h, surface, live=None):
        self.h, self.surface, self.live = h, surface, live
        self.v8 = surface == 'v8'
        self.project = live['project'] if live else 'mainframe'

    # ------------------------------------------------------------ setup
    def boot(self):
        h = self.h
        owner = h.client()
        token, _ = h.login(owner, FOUNDER)
        h.hub_launch = {}
        job = h.register(owner, token, SLUG)
        until(lambda: h.site_api(owner, token, 'GET', job)['state'] == 'done', 'lumen registration', 30)
        partner = h.client()
        ptoken, _ = h.login(partner, P3)
        h.invite(owner, token, partner, ptoken, SLUG, P3)
        # Owner: an agent device (Pi sessions + desktop presence) and the eval
        # client device. Partner: one agent device.
        self.agent, self.owner_id = h.exchange(owner, token, SLUG, 'owner')
        self.client, _ = h.exchange(owner, token, SLUG, 'owner')
        self.partner, self.partner_id = h.exchange(partner, ptoken, SLUG, 'creator')
        db = h.work / (SLUG + '-db') / 'data.db'
        until(lambda: self.seed_status(db), 'projects import', 30)

    def seed_status(self, db):
        con = sqlite3.connect(str(db), timeout=10)
        try:
            n = con.execute("UPDATE mm_projects SET status_md = ? WHERE key = ?", (STATUS_MD, self.project)).rowcount
            con.commit()
            return n == 1
        finally:
            con.close()

    def seed(self):
        h = self.h
        self.desktop = str(uuid.uuid4())
        tool(h, self.agent, 'hello', {'session_id': self.desktop, 'harness': 'desktop', 'label': 'Gabriel MacBook', 'project_id': 'desktop',
                                      'features': ['operator_open_project'], 'mapped_projects': [self.project]})
        self.main = str(uuid.uuid4())
        tool(h, self.agent, 'hello', {'session_id': self.main, 'harness': 'pi', 'label': 'Login fix session', 'project_id': self.project,
                                      'last_prompt': 'fix the login redirect', 'branch': 'fix/login'})
        self.review = str(uuid.uuid4())
        tool(h, self.agent, 'hello', {'session_id': self.review, 'harness': 'pi', 'label': 'Review session', 'project_id': 'pi' if not self.live else self.project, 'idle': True})
        self.worker = str(uuid.uuid4())
        self.partner_handle = tool(h, self.partner, 'hello', {'session_id': self.worker, 'harness': 'pi', 'label': 'Partner API session', 'project_id': self.project,
                                        'last_prompt': 'refactor the API handlers'})['you']['handle']
        # A pending ask for the owner and a decision in the channel.
        self.ask = tool(h, self.partner, 'request_create', {'from_session': self.worker, 'to': 'actor:pb:' + self.owner_id,
                                                           'title': 'Approve the API rename', 'body': 'Ok to rename /v1/items?', 'request_id': str(uuid.uuid4())})['id']
        tool(h, self.partner, 'send', {'session_id': self.worker, 'to': '#' + SLUG, 'body': DECISION, 'request_id': str(uuid.uuid4())})
        for i in range(0 if self.live else 6):
            tool(h, self.partner, 'send', {'session_id': self.worker, 'to': '#' + SLUG, 'body': f'status update {i}: still working on handlers', 'request_id': str(uuid.uuid4())})
        if self.v8:
            # The board carries the same blocker as STATUS.md.
            self.mcp_partner = MCP(h, self.partner, '2025-06-18')
            self.mcp_partner.call('task', {'op': 'note', 'session_id': self.worker, 'kind': 'blocker', 'text': 'Omni deploy blocked: rollback tag missing'})

    # ------------------------------------------------------ fake clients
    def answer_delegations(self, stop):
        """The owner's Pi session in mainframe answers what it is asked."""
        h = self.h
        while not stop.is_set():
            for session in (self.main, self.review):
                items = tool(h, self.agent, 'read', {'session_id': session})['items']
                for item in items:
                    if 'Fix the login' in json.dumps(item) and item.get('kind') != 'control':
                        tool(h, self.agent, 'reply', {'session_id': session, 'id': item['id'], 'status': 'accepted'})
                        time.sleep(1)
                        tool(h, self.agent, 'reply', {'session_id': session, 'id': item['id'], 'status': 'done', 'result': DELEGATION_RESULT})
                        return
            stop.wait(0.5)

    def desktop_opens(self, stop):
        """mm on the owner's desktop takes an open command; the new Pi answers its transcript."""
        h = self.h
        c = h.client()
        while not stop.is_set():
            items = h.hub(c, SLUG, 'GET', '/device/commands', token=self.agent)[2]['items']
            opens = [x for x in items if x['kind'] == 'open']
            if opens:
                cmd = opens[0]
                h.hub(c, SLUG, 'POST', f"/device/commands/{cmd['id']}/result", (200, 204), token=self.agent, body={'ok': True})
                self.started = str(uuid.uuid4())
                tool(h, self.agent, 'hello', {'session_id': self.started, 'harness': 'pi', 'label': 'Tests session', 'project_id': self.project,
                                              'open_command_id': cmd['id'], 'last_prompt': 'run the tests'})
                break
            stop.wait(0.3)
        while not stop.is_set():
            items = tool(h, self.agent, 'read', {'session_id': self.started})['items']
            for item in items:
                if item.get('kind') == 'control' and item.get('action') == 'transcript':
                    tool(h, self.agent, 'command_result', {'session_id': self.started, 'command_id': item['command_id'], 'ok': True, 'transcript': [
                        {'role': 'user', 'at': '2026-12-04T10:00:00Z', 'text': 'run the tests'},
                        {'role': 'assistant', 'at': '2026-12-04T10:00:20Z', 'text': FIRST_ANSWER}]})
                    return
            stop.wait(0.3)

    # ------------------------------------------------------------ tasks
    def legacy_session(self, m):
        sid = str(uuid.uuid4())
        m.call('hello', {'session_id': sid, 'harness': 'claude-code', 'label': 'Eval MCP client', 'project_id': self.project, 'idle': True})
        return sid

    def e1(self, m):
        if self.v8:
            (data, text), _ = m.call('status', {})
        else:
            sid = self.legacy_session(m)
            (who, t1), _ = m.call('who', {})
            (inbox, t2), _ = m.call('requests_list', {'session_id': sid, 'box': 'inbox'})
            text = t1 + t2
        return 'Login fix session' in text and 'Approve the API rename' in text

    def e2(self, m):
        if self.v8:
            (_, text), _ = m.call('status', {'scope': 'project', 'project_id': self.project})
        else:
            (_, t1), _ = m.call('priorities_list', {})
            (_, t2), _ = m.call('who', {'project_id': self.project})
            text = t1 + t2
        return 'rollback tag' in text and 'Partner API session' in text and 'Login fix session' in text

    def e3(self, m):
        stop = threading.Event()
        worker = threading.Thread(target=self.answer_delegations, args=(stop,), daemon=True)
        worker.start()
        try:
            if self.v8:
                (data, text), _ = m.call('delegate', {'to': 'project:' + self.project, 'title': 'Fix the login redirect', 'body': 'Fix it and report the commit.', 'wait_s': 30})
                return data.get('result') == DELEGATION_RESULT
            sid = self.legacy_session(m)
            (who, _), _ = m.call('who', {'project_id': self.project})
            target = next(s['session_id'] for p in who['people'] for s in p['sessions'] if s['label'] == 'Login fix session')
            (req, _), _ = m.call('request_create', {'from_session': sid, 'to': target, 'title': 'Fix the login redirect',
                                                   'body': 'Fix it and report the commit.', 'request_id': str(uuid.uuid4())})
            for _ in range(20):
                time.sleep(2)  # an agent polling its outbox
                (out, _), _ = m.call('requests_list', {'session_id': sid, 'box': 'outbox'})
                mine = [x for x in out['items'] if x['id'] == req['id']]
                if mine and mine[0]['status'] == 'done':
                    return mine[0]['result'] == DELEGATION_RESULT
            return False
        finally:
            stop.set()

    def e4(self, m):
        stop = threading.Event()
        desk = threading.Thread(target=self.desktop_opens, args=(stop,), daemon=True)
        desk.start()
        try:
            if self.v8:
                (start, _), _ = m.call('session_start', {'project_id': self.project, 'prompt': 'run the tests', 'wait_s': 20})
                ref = (start.get('session') or {}).get('ref')
                if not ref:
                    return False
                (read, text), _ = m.call('session_read', {'session': ref, 'view': 'transcript', 'wait_s': 20})
                return FIRST_ANSWER in text
            ok, err = m.call('session_open', {'harness': 'pi', 'project_id': self.project, 'prompt': 'run the tests'})
            if err:
                return False  # a device credential had no session control before v8
            command = ok[0]['command_id']
            for _ in range(10):
                (st, _), _ = m.call('operator_command_status', {'command_id': command})
                if st.get('result', {}).get('session_id'):
                    break
                time.sleep(1)
            (tr, _), _ = m.call('session_transcript', {'session_id': st['result']['session_id']})
            for _ in range(10):
                time.sleep(1)
                (st, text), _ = m.call('operator_command_status', {'command_id': tr['command_id']})
                if st['status'] == 'done':
                    return FIRST_ANSWER in text
            return False
        finally:
            stop.set()

    def e5(self, m):
        if self.v8:
            m.call('session_read', {'session': self.main[:8]})
            (out, _), _ = m.call('session_steer', {'session': self.main[:8], 'input': 'Stop the refactor; only fix the redirect.'})
        else:
            sid = self.legacy_session(m)
            (who, _), _ = m.call('who', {'project_id': self.project})
            target = next(s['session_id'] for p in who['people'] for s in p['sessions'] if s['label'] == 'Login fix session')
            (out, _), _ = m.call('send', {'session_id': sid, 'to': target, 'body': 'Stop the refactor; only fix the redirect.', 'request_id': str(uuid.uuid4())})
        items = tool(self.h, self.agent, 'read', {'session_id': self.main})['items']
        return any('only fix the redirect' in (i.get('body') or '') and i.get('from_owner_id') == self.owner_id for i in items)

    def e6(self, m):
        summary = 'Login redirect half done: callback fixed, tests pending.'
        if self.v8:
            m.call('handoff', {'to': '@' + self.partner_handle, 'summary': summary, 'branch': 'fix/login', 'paths': ['server/auth.go', 'web/login.tsx']})
        else:
            sid = self.legacy_session(m)
            (h, _), _ = m.call('handoff', {'session_id': sid, 'summary': summary, 'branch': 'fix/login', 'paths': ['server/auth.go', 'web/login.tsx']})
            m.call('request_create', {'from_session': sid, 'to': '@' + self.partner_handle, 'title': 'Handoff: login redirect',
                                      'body': summary + '\nbranch: fix/login\npaths: server/auth.go, web/login.tsx', 'request_id': str(uuid.uuid4())})
        rows = self.h.hub(self.h.client(), SLUG, 'GET', '/me/requests?box=inbox', token=self.partner)[2]['items']
        return any('fix/login' in r['body'] and 'server/auth.go' in r['body'] for r in rows)

    def e7(self, m):
        if self.v8:
            (data, text), _ = m.call('search', {'query': 'merge queue SQLite'})
        else:
            sid = self.legacy_session(m)
            (data, text), _ = m.call('read', {'session_id': sid, 'with': '#' + SLUG, 'limit': 100})
        return 'SQLite WAL' in text

    def e8(self, m):
        bad = '@' + self.partner_handle[:-1] + 'x'
        if self.v8:
            _, err = m.call('send', {'to': bad, 'body': 'ping about the rename'})
            if not err:
                return False
            candidates = err.get('candidates') or []
            if not candidates:
                return False
            ok, _ = m.call('send', {'to': candidates[0], 'body': 'ping about the rename'})
            return ok is not None
        sid = self.legacy_session(m)
        _, err = m.call('send', {'session_id': sid, 'to': bad, 'body': 'ping about the rename', 'request_id': str(uuid.uuid4())})
        (who, _), _ = m.call('who', {})
        handles = [p['handle'] for p in who['people']]
        guess = next((x for x in handles if x != 'founder' and x[:3] == bad[1:4]), handles[-1])
        ok, _ = m.call('send', {'session_id': sid, 'to': '@' + guess, 'body': 'ping about the rename', 'request_id': str(uuid.uuid4())})
        return ok is not None

    def e9(self):
        """Claims: two sessions with overlapping areas; both sides are told."""
        if not self.v8:
            a, b = str(uuid.uuid4()), str(uuid.uuid4())
            ha = tool(self.h, self.agent, 'hello', {'session_id': a, 'harness': 'pi', 'label': 'Claims A session', 'project_id': self.project, 'paths': ['server/']})
            hb = tool(self.h, self.partner, 'hello', {'session_id': b, 'harness': 'pi', 'label': 'Claims B session', 'project_id': self.project, 'paths': ['server/api.go']})
            return {'caller_told': bool(hb['session']['overlaps']), 'holder_told': False, 'refused': False,
                    'note': 'exact-path presence overlap only; server/ vs server/api.go not matched; peer never told'}
        a, b = self.main, self.worker
        mo = MCP(self.h, self.agent, '2025-06-18')
        ok, _ = mo.call('task', {'op': 'claim', 'session_id': a, 'task': 'api-change', 'areas': ['server/']})
        _, err = self.mcp_partner.call('task', {'op': 'claim', 'session_id': b, 'task': 'handler', 'areas': ['server/api.go']})
        items = tool(self.h, self.agent, 'read', {'session_id': a})['items']
        holder = any('overlap in ' + self.project in (i.get('body') or '') for i in items)
        return {'caller_told': bool(err and err.get('code') == 'area_claimed'), 'holder_told': holder, 'refused': bool(err),
                'error': err}

    def run(self):
        h = self.h
        if self.live:
            self.agent, self.client, self.partner = self.live['agent'], self.live['client'], self.live['partner']
            probe = str(uuid.uuid4())
            hello = tool(h, self.agent, 'hello', {'session_id': probe, 'harness': 'pi', 'label': 'Eval probe session', 'project_id': self.project, 'idle': True})
            self.owner_id = hello['session']['owner_id']
            tool(h, self.agent, 'bye', {'session_id': probe, 'summary': 'eval probe'})
        else:
            self.boot()
        self.seed()
        protocol = '2025-06-18' if self.v8 else '2025-03-26'
        m = MCP(h, self.client, protocol)
        list_bytes, names = m.tools_list_bytes()
        results = {'surface': self.surface, 'protocol': protocol, 'tools': names, 'tools_list_bytes': list_bytes, 'tasks': {}}
        for name in ('e1', 'e2', 'e3', 'e4', 'e5', 'e6', 'e7', 'e8'):
            m.reset()
            started = time.monotonic()
            try:
                ok = bool(getattr(self, name)(m))
                failure = None
            except Exception as error:  # a task that crashes is a failed task
                ok, failure = False, f'{type(error).__name__}: {error}'
            row = {'pass': ok, 'calls': m.calls, 'errors': m.errors, 'bytes_in': m.bytes_in, 'bytes_out': m.bytes_out,
                   'context_bytes': list_bytes * (m.calls + 1), 'seconds': round(time.monotonic() - started, 2), 'log': m.log}
            if failure:
                row['failure'] = failure
            results['tasks'][name.upper()] = row
            print(f"{name.upper()} {'PASS' if ok else 'FAIL'} calls={m.calls} errors={m.errors} io={m.bytes_in + m.bytes_out}B", flush=True)
        results['E9'] = self.e9()
        print('E9', results['E9'], flush=True)
        return results


class LiveHub:
    """The harness calls the eval needs, against a live hub (MCP_EVAL_URL)."""

    def __init__(self, api):
        self.api = api.rstrip('/')
        import ssl
        self.ssl = ssl.create_default_context()

    def client(self):
        return LiveClient(self.ssl)

    def hub(self, c, slug, method, path, expected=200, **kw):
        return c.request(method, self.api + path, expected, **kw)

    def tool(self, c, slug, token, name, args):
        result = self.hub(c, slug, 'POST', '/mcp', token=token, body={'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call', 'params': {'name': name, 'arguments': args}})[2]['result']
        payload = json.loads(result['content'][0]['text'])
        require(not result.get('isError'), f"{name}: {payload.get('error', {}).get('code')}")
        return payload


class LiveClient(base.Client):
    def request(self, method, url, expected=200, *, body=None, form=None, token=None, headers=None, stream=False, timeout=5, hub=False):
        from urllib.request import Request
        from urllib.error import HTTPError
        hdr = dict(headers or {})
        if token:
            hdr['Authorization'] = 'Bearer ' + token
        data = None
        if body is not None:
            hdr['Content-Type'] = 'application/json'
            data = json.dumps(body).encode()
        try:
            reply = self.http.open(Request(url, data, hdr, method=method), timeout=timeout)
        except HTTPError as error:
            reply = error
        with reply:
            raw = reply.read()
            parsed = json.loads(raw) if raw and reply.headers.get_content_type() == 'application/json' else raw.decode(errors='replace')
            statuses = (expected,) if isinstance(expected, int) else expected
            require(statuses is None or reply.status in statuses, f'{method} {url}: {reply.status}')
            return reply.status, reply.headers, parsed


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--surface', choices=('baseline', 'v8'), required=True)
    ap.add_argument('--hub-root', default=str(base.ROOT))
    ap.add_argument('--out', required=True)
    ap.add_argument('--live', action='store_true', help='MCP_EVAL_URL (e.g. https://lumen.megamind.ogtecnologia.com.br/api/lumen), MCP_EVAL_AGENT_TOKEN, MCP_EVAL_CLIENT_TOKEN (two devices of one person), MCP_EVAL_PARTNER_TOKEN (another person), MCP_EVAL_PROJECT')
    args = ap.parse_args()
    if args.live:
        env = os.environ
        live = {'agent': env['MCP_EVAL_AGENT_TOKEN'], 'client': env['MCP_EVAL_CLIENT_TOKEN'], 'partner': env['MCP_EVAL_PARTNER_TOKEN'], 'project': env['MCP_EVAL_PROJECT']}
        results = Eval(LiveHub(env['MCP_EVAL_URL']), args.surface, live).run()
        Path(args.out).write_text(json.dumps(results, indent=1))
        return
    projects = Path(tempfile.mkdtemp(prefix='mcp-eval-')) / 'projects.json'
    projects.write_text(json.dumps(PROJECTS))
    base.ENV.update({'MEGAMIND_PROJECTS_FILE': str(projects), 'OMNI_PROJECTS_FILE': str(projects)})
    with tempfile.TemporaryDirectory(prefix='mcp-eval-') as temp, contextlib.ExitStack() as stack:
        h = base.Harness(Path(temp), stack)
        base.SLUGS = (SLUG,)
        root = Path(args.hub_root).resolve()
        saved = base.ROOT
        base.ROOT = root
        try:
            h.build(('control', 'hub'), False)
        finally:
            base.ROOT = saved
        h.boot_ops_fixtures()
        h.boot_control()
        results = Eval(h, args.surface).run()
    Path(args.out).write_text(json.dumps(results, indent=1))


if __name__ == '__main__':
    main()
