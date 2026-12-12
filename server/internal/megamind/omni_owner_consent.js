(() => {
  'use strict';
  const get = (id) => document.getElementById(id);
  const select = get('clients');
  const grant = get('grant');
  const status = get('status');
  const api = document.body.dataset.api;
  const authKey = 'pocketbase_auth';
  const preferred = new URLSearchParams(location.search).get('client');
  let model, token, busy = false;

  function date(value) {
    return value ? new Date(value.replace(' ', 'T')).toLocaleString('pt-BR') : 'não registrado';
  }

  function showSelection() {
    const client = model?.clients.find((item) => item.id === select.value);
    get('details').textContent = client
      ? `Retorno: ${client.hosts.join(', ')} · Cadastro: ${date(client.registered)} · Último uso: ${date(client.last_used)} · ID: ${client.id}`
      : '';
    grant.disabled = busy || !client || !model.can_grant;
  }

  function render() {
    const selected = select.value || preferred;
    select.replaceChildren(new Option('Selecione um conector', ''));
    for (const client of model.clients) select.add(new Option(client.name, client.id));
    if (model.clients.some((client) => client.id === selected)) select.value = selected;
    if (!model.clients.length) select.options[0].textContent = 'Nenhum conector OAuth disponível';
    get('account').textContent = model.account;
    get('consent').hidden = false;
    showSelection();
    const grants = get('grants');
    grants.replaceChildren();
    for (const item of model.grants) {
      const row = document.createElement('li');
      const state = item.revoked_at ? `Revogada em ${date(item.revoked_at)}` : `Validade: ${date(item.expires_at)}`;
      row.textContent = `${item.client_label} (${item.oauth_client_id}) — ${item.scopes.join(', ')} — ${state} `;
      if (!item.revoked_at) {
        const button = document.createElement('button');
        button.type = 'button';
        button.textContent = 'Revogar';
        button.onclick = () => update('revoke', item.id);
        row.append(button);
      }
      grants.append(row);
    }
    if (!model.grants.length) {
      const row = document.createElement('li');
      row.textContent = 'Nenhuma autorização de operador.';
      grants.append(row);
    }
  }

  async function request(method, bearer, options = {}) {
    return fetch(api, {
      method, mode: 'same-origin', credentials: 'omit', redirect: 'error',
      ...options, headers: { Authorization: `Bearer ${bearer}`, ...options.headers },
    });
  }

  function browserToken() {
    try { return JSON.parse(localStorage.getItem(authKey))?.token || ''; }
    catch { return ''; }
  }

  async function load(message = '') {
    token = browserToken();
    model = undefined;
    get('consent').hidden = true;
    get('login').hidden = true;
    if (token) {
      const response = await request('GET', token);
      if (response.ok) {
        model = await response.json();
        render();
        status.textContent = message;
        return;
      }
      if (response.status === 403) {
        status.textContent = 'Esta conta não tem acesso nesta empresa.';
        return;
      }
      if (response.status !== 401) throw new Error();
    }
    get('login').hidden = false;
    status.textContent = 'Entre no hub para continuar.';
  }

  async function run(work) {
    if (busy) return;
    busy = true;
    get('reload').disabled = true;
    showSelection();
    try { await work(); }
    catch { status.textContent = 'Não foi possível concluir. Atualize e tente novamente.'; }
    finally { busy = false; get('reload').disabled = false; showSelection(); }
  }

  function update(action, id) {
    run(async () => {
      if (browserToken() !== token) return load('A conta mudou. Revise e confirme novamente.');
      const response = await request('POST', token, {
        headers: { 'Content-Type': 'application/json', 'X-Owner-Consent-CSRF': model.csrf },
        body: JSON.stringify({ action, id }),
      });
      if (response.status === 401 || response.status === 403 || response.status === 404) {
        return load('A confirmação não está mais disponível. Revise e tente novamente.');
      }
      if (!response.ok) throw new Error();
      return load(action === 'grant' ? 'Autoridade concedida.' : 'Autorização revogada.');
    });
  }

  select.onchange = showSelection;
  grant.onclick = () => update('grant', select.value);
  get('reload').onclick = () => run(() => load());
  window.addEventListener('storage', (event) => { if (event.key === authKey) run(() => load()); });
  run(() => load());
})();
