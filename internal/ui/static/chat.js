import { streamChat } from './api.js';
import { el, svg } from './dom.js';
import { Voice } from './voice.js';
import { renderMarkdown } from './markdown.js';
import { api } from './api.js';

// Chat panel: text over SSE, an outlined mic, and a filled send (arrow-up)
// button. Mic turns red with a pulsing ring while listening.
export function mountChat(root, config, hooks = {}) {
  const history = [];
  const log = el('div', { class: 'log' });
  const status = el('span', { class: 'chat-status muted' });
  const input = el('textarea', {
    placeholder: config.chat ? 'Ask about services, events, issues…' : 'Chat is off (start the agent with --gemini)',
    disabled: !config.chat,
    'aria-label': 'Message',
  });
  const idleVoiceTip = config.voice ? `Start voice (${config.voice_model || 'live'})` : 'Voice is off';
  const voiceBtn = iconButton('mic', idleVoiceTip, micIcon());
  voiceBtn.disabled = !config.voice;
  voiceBtn.setAttribute('aria-pressed', 'false');
  const sendBtn = iconButton('send', 'Send message', sendIcon());
  sendBtn.type = 'submit';
  const hint = el('div', { class: 'chat-voice-hint hidden', 'aria-live': 'polite' });
  const form = el('form', { class: 'chat-input', onsubmit: (e) => { e.preventDefault(); send(); } },
    input, el('div', { class: 'chat-side' }, el('div', { class: 'chat-actions' }, sendBtn, voiceBtn), hint));
  input.addEventListener('keydown', (e) => { if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); send(); } });
  input.addEventListener('input', syncSend);
  root.append(el('div', { class: 'bar' }, el('span', {}, `chat · ${config.chat_model || 'off'}`), status), log, form);

  const services = new Set();
  const loadServices = async () => {
    try {
      const data = await api.services({ limit: 500 });
      services.clear();
      for (const s of data.services || []) {
        if (s.name) services.add(s.name);
        if (s.id) services.add(s.id);
      }
    } catch { /* catalog is optional for chips */ }
  };
  loadServices();

  const mdOpts = () => ({
    services,
    onIssue: hooks.onIssue,
    onService: hooks.onService,
  });

  const add = (cls, text) => {
    const m = el('div', { class: `msg ${cls}` }, text);
    log.append(m);
    log.scrollTop = log.scrollHeight;
    return m;
  };
  const note = (text) => add('note', text);

  function addModel(text) {
    const m = el('div', { class: 'msg model' });
    m.append(renderMarkdown(text || '', mdOpts()));
    log.append(m);
    log.scrollTop = log.scrollHeight;
    return m;
  }
  function updateModel(m, text) {
    m.replaceChildren(renderMarkdown(text || '', mdOpts()));
    log.scrollTop = log.scrollHeight;
  }

  let busy = false;
  function syncSend() {
    const empty = !input.value.trim();
    sendBtn.disabled = !config.chat || busy || empty;
    sendBtn.setAttribute('title', !config.chat ? 'Chat is off' : (empty ? 'Type a message to send' : 'Send message'));
    sendBtn.setAttribute('aria-label', sendBtn.getAttribute('title'));
  }
  syncSend();

  async function send() {
    const text = input.value.trim();
    if (!text || busy) return;
    busy = true; syncSend(); input.value = '';
    history.push({ role: 'user', text });
    add('user', text);
    const pending = note('thinking…');
    let answer = '';
    let modelMsg = null;
    try {
      await streamChat(history, (ev) => {
        if (ev.type === 'tool') pending.textContent = `calling ${ev.tool}…`;
        else if (ev.type === 'text') {
          answer += ev.text;
          if (!modelMsg) {
            pending.remove();
            modelMsg = addModel(answer);
          } else {
            updateModel(modelMsg, answer);
          }
        } else if (ev.type === 'error') note(`error: ${ev.text}`);
      });
    } catch (e) {
      note(`error: ${e.message}`);
    }
    if (pending.isConnected) pending.remove();
    if (answer) history.push({ role: 'model', text: answer });
    else if (!modelMsg) { /* keep the thinking note already removed */ }
    busy = false; syncSend();
    input.focus();
  }

  // Deferred tasks: the agent books them with schedule_task and a task actor
  // runs each one later. Poll for finished ones and post the result as a
  // message from the agent, also into history so follow-up questions see it.
  if (config.scheduler) {
    const seen = new Set();
    let first = true;
    const poll = async () => {
      if (busy) return; // never interleave with a streaming answer
      let data;
      try { data = await api.scheduled(); } catch { return; }
      for (const j of (data.jobs || []).slice().reverse()) {
        if (j.status !== 'done' && j.status !== 'failed') continue;
        if (seen.has(j.id)) continue;
        seen.add(j.id);
        if (first) continue; // finished before this page was opened
        if (j.status === 'failed') { note(`scheduled task ${j.id} (${j.task}) failed: ${j.error || 'unknown error'}`); continue; }
        const due = j.due_at ? new Date(j.due_at).toLocaleTimeString() : '';
        const text = `⏰ **Scheduled task \`${j.id}\`: ${j.task}** (due ${due})\n\n${j.result || ''}`;
        addModel(text);
        const last = history[history.length - 1];
        if (last && last.role === 'model') last.text += `\n\n${text}`;
        else history.push({ role: 'model', text });
      }
      first = false;
    };
    poll();
    setInterval(poll, 10000);
  }

  let voice = null;
  let live = { user: null, model: null };
  const transcript = (role, text) => {
    if (!live[role]) {
      live[role] = role === 'model' ? addModel('') : add('user', '');
      live[role]._buf = '';
    }
    live[role]._buf = (live[role]._buf || '') + text;
    if (role === 'model') updateModel(live[role], live[role]._buf);
    else live[role].textContent = live[role]._buf;
    log.scrollTop = log.scrollHeight;
  };
  function setListening(on) {
    voiceBtn.classList.toggle('on', on);
    voiceBtn.setAttribute('aria-pressed', on ? 'true' : 'false');
    const tip = on ? 'Stop voice — listening, tap to stop' : idleVoiceTip;
    voiceBtn.setAttribute('title', tip);
    voiceBtn.setAttribute('aria-label', on ? 'Stop voice' : (config.voice ? 'Start voice' : 'Voice is off'));
    hint.textContent = on ? 'Listening… tap to stop' : '';
    hint.classList.toggle('hidden', !on);
    status.textContent = on ? 'Listening… tap to stop' : '';
  }
  voiceBtn.addEventListener('click', async () => {
    if (voice) { voice.stop(); return; }
    voice = new Voice({
      onReady: (model) => { setListening(true); note(`voice on · ${model}`); },
      onTranscript: (role, text) => transcript(role, text),
      onTool: (name) => note(`calling ${name}…`),
      onTurn: () => {
        for (const role of ['user', 'model']) {
          const node = live[role];
          if (!node) continue;
          const text = (node._buf || node.textContent || '').trim();
          if (text) history.push({ role, text });
        }
        live = { user: null, model: null };
      },
      onError: (msg) => note(`voice: ${msg}`),
      onClose: () => { setListening(false); voice = null; note('voice off'); },
    });
    try { await voice.start(); } catch (e) { note(`voice: ${e.message}`); voice?.stop(); }
  });
}

function iconButton(kind, label, icon) {
  return el('button', { type: 'button', class: `icon-btn ${kind}`, title: label, 'aria-label': label }, icon);
}

function micIcon() {
  return svg('svg', { viewBox: '0 0 24 24', fill: 'none', 'aria-hidden': 'true' },
    svg('rect', { x: '9', y: '3', width: '6', height: '11', rx: '3', stroke: 'currentColor', 'stroke-width': '1.8' }),
    svg('path', { d: 'M6.5 11.5a5.5 5.5 0 0 0 11 0M12 17v4', stroke: 'currentColor', 'stroke-width': '1.8', 'stroke-linecap': 'round' }));
}

function sendIcon() {
  return svg('svg', { viewBox: '0 0 24 24', fill: 'none', 'aria-hidden': 'true' },
    svg('path', {
      d: 'M12 19V6M6.8 11.2 12 6l5.2 5.2',
      stroke: 'currentColor', 'stroke-width': '2.1', 'stroke-linecap': 'round', 'stroke-linejoin': 'round',
    }));
}
