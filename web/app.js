  'use strict';
  let token = '';
  async function api(path, method = 'GET', body) {
    const headers = {'Accept':'application/json'};
    if (token) headers.Authorization = 'Bearer ' + token;
    const requestBody = body === undefined ? '' : JSON.stringify(body);
    if (body !== undefined) headers['Content-Type'] = 'application/json';
    try {
      const response = await window.secureChannel.request('/api/v1' + path, method, headers, requestBody);
      const raw = response.body;
      let data; try { data = raw ? JSON.parse(raw) : null; } catch { data = raw; }
      const requestIdEntry = Object.entries(response.headers).find(([name]) => name.toLowerCase() === 'x-request-id');
      document.querySelector('#out').textContent = JSON.stringify({http_status:response.status, request_id:requestIdEntry?.[1]?.[0] || null, response:data}, null, 2);
      return {status:response.status, data};
    } catch (error) {
      document.querySelector('#out').textContent = 'Ошибка защищённого соединения: ' + String(error);
      return {status:0, data:null};
    }
  }
  async function login() {
    const result = await api('/auth/login','POST',{university_id:document.querySelector('#uid').value,password:document.querySelector('#pwd').value});
    if (result.data && result.data.access_token) {
      token = result.data.access_token;
      document.querySelector('#who').textContent = result.data.user.full_name + ' (' + result.data.user.role + ')';
    }
  }
  async function logout() { if (!token) { document.querySelector('#who').textContent = 'Нет активной сессии'; return; } await api('/auth/logout','POST',{}); token=''; document.querySelector('#who').textContent='Нет активной сессии в этом окне.'; }
  async function createApp() {
    const r = await api('/applications','POST',{document_type_code:document.querySelector('#type').value,comment:document.querySelector('#comment').value});
    if (r.data && r.data.application_id) document.querySelector('#appId').value = r.data.application_id;
  }
  function listApps() {
    const params = new URLSearchParams({page:document.querySelector('#page').value || '1',page_size:document.querySelector('#pageSize').value || '20'});
    for (const [id,key] of [['filterStatus','status'],['filterType','document_type_code'],['createdFrom','created_from'],['createdTo','created_to']]) { const value=document.querySelector('#'+id).value.trim(); if(value) params.set(key,value); }
    api('/applications?'+params.toString());
  }
  function getApp() { api('/applications/'+encodeURIComponent(document.querySelector('#appId').value.trim())); }

  async function aiCompletenessCheck() {
    const documentTypeCode =
        document.querySelector('#type').value;

    const comment =
        document.querySelector('#comment').value.trim();

    const resultElement =
        document.querySelector('#aiResult');

    resultElement.textContent = 'Локальная модель анализирует комментарий...';

    const response = await api(
        '/ai/completeness-check',
        'POST',
        {
          document_type_code: documentTypeCode,
          comment: comment
        }
    );

    if (response.status !== 200 || !response.data) {
      resultElement.textContent =
          'Не удалось выполнить AI-анализ. ' +
          'Посмотрите подробности в разделе «Ответ API».';
      return;
    }

    const analysis = response.data.analysis;

    if (!analysis) {
      resultElement.textContent =
          'Модель вернула ответ в неожиданном формате.';
      return;
    }

    const titles = {
      clear: 'Комментарий достаточно понятен',
      clarification_recommended: 'Рекомендуется уточнить детали',
      insufficient_context: 'Недостаточно информации'
    };

    const lines = [];

    lines.push('Результат AI-анализа:');
    lines.push('');
    lines.push(titles[analysis.assessment] || analysis.assessment);
    lines.push('');
    lines.push('Краткое содержание:');
    lines.push(analysis.summary || 'Нет резюме.');

    if (Array.isArray(analysis.missing_details) &&
        analysis.missing_details.length > 0) {
      lines.push('');
      lines.push('Что желательно уточнить:');

      analysis.missing_details.forEach((detail, index) => {
        lines.push((index + 1) + '. ' + detail);
      });
    }

    if (analysis.clarifying_question) {
      lines.push('');
      lines.push('Вопрос от AI:');
      lines.push(analysis.clarifying_question);
    }

    lines.push('');
    lines.push(
        'Это рекомендация. Вы можете дополнить комментарий ' +
        'или отправить заявку без изменений.'
    );

    resultElement.textContent = lines.join('\n');
  }
  function changeStatus() { api('/applications/'+encodeURIComponent(document.querySelector('#appId').value.trim())+'/status','PATCH',{status:document.querySelector('#newStatus').value,reason:document.querySelector('#reason').value}); }
  async function issue() {
    const r=await api('/applications/'+encodeURIComponent(document.querySelector('#appId').value.trim())+'/issue','POST',{document_title:document.querySelector('#documentTitle').value});
    if(r.data && r.data.document_id) document.querySelector('#docId').value=r.data.document_id;
  }
  function getDocument() { api('/documents/'+encodeURIComponent(document.querySelector('#docId').value.trim())); }
  function audit() { api('/audit/events'); }
  function recoveryRequest() { api('/auth/recovery','POST',{university_id:document.querySelector('#recoveryUid').value.trim()}); }
  function recoveryConfirm() { api('/auth/recovery/confirm','POST',{code:document.querySelector('#recoveryCode').value.trim(),new_password:document.querySelector('#newPassword').value}); }

// Event handlers are external so the browser can enforce a strict CSP.
document.addEventListener('click', (event) => {
  const button = event.target.closest('[data-action]');
  if (!button) return;
  const actions = {
    login,
    logout,
    recoveryRequest,
    recoveryConfirm,
    createApp,
    listApps,
    getApp,
    aiCompletenessCheck,
    changeStatus,
    issue,
    getDocument,
    audit
  };
  const action = actions[button.dataset.action];
  if (typeof action === 'function') action();
});
