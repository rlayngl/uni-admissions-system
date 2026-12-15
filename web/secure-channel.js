'use strict';

// LR №7 educational secure channel. It encrypts the complete REST request
// (method, target, headers and body) and response payload with AES-256-GCM.
window.secureChannel = (() => {
  const encoder = new TextEncoder();
  const decoder = new TextDecoder();
  const handshakePath = '/api/v1/_secure/handshake';
  const finishPath = '/api/v1/_secure/finish';
  const messagePath = '/api/v1/_secure/message';
  const protocolLabel = 'LR7-SC-v1';

  let session = null;
  let requestQueue = Promise.resolve();

  function concatBytes(...items) {
    const total = items.reduce((sum, item) => sum + item.length, 0);
    const result = new Uint8Array(total);
    let offset = 0;
    for (const item of items) {
      result.set(item, offset);
      offset += item.length;
    }
    return result;
  }

  function toBase64(bytes) {
    let binary = '';
    const chunkSize = 0x8000;
    for (let offset = 0; offset < bytes.length; offset += chunkSize) {
      binary += String.fromCharCode(...bytes.subarray(offset, offset + chunkSize));
    }
    return btoa(binary);
  }

  function fromBase64(value) {
    const binary = atob(value);
    const bytes = new Uint8Array(binary.length);
    for (let index = 0; index < binary.length; index += 1) {
      bytes[index] = binary.charCodeAt(index);
    }
    return bytes;
  }

  function fromHex(value) {
    if (typeof value !== 'string' || value.length % 2 !== 0 || !/^[0-9a-f]+$/i.test(value)) {
      throw new Error('некорректный идентификатор защищённой сессии');
    }
    const result = new Uint8Array(value.length / 2);
    for (let index = 0; index < result.length; index += 1) {
      result[index] = Number.parseInt(value.slice(index * 2, index * 2 + 2), 16);
    }
    return result;
  }

  function sequenceBytes(sequence) {
    let value = sequence;
    const result = new Uint8Array(8);
    for (let index = 7; index >= 0; index -= 1) {
      result[index] = Number(value & 0xffn);
      value >>= 8n;
    }
    return result;
  }

  function makeNonce(baseIV, sequence) {
    const nonce = new Uint8Array(baseIV);
    const encodedSequence = sequenceBytes(sequence);
    for (let index = 0; index < 8; index += 1) {
      nonce[nonce.length - 8 + index] ^= encodedSequence[index];
    }
    return nonce;
  }

  function makeAAD(sessionID, direction, sequence) {
    return concatBytes(
      encoder.encode(protocolLabel + '\0'),
      fromHex(sessionID),
      encoder.encode(direction + '\0'),
      sequenceBytes(sequence)
    );
  }

  async function sha256(data) {
    return new Uint8Array(await crypto.subtle.digest('SHA-256', data));
  }

  async function hmacSHA256(keyBytes, message) {
    const key = await crypto.subtle.importKey(
      'raw', keyBytes, {name: 'HMAC', hash: 'SHA-256'}, false, ['sign']
    );
    return new Uint8Array(await crypto.subtle.sign('HMAC', key, message));
  }

  async function establishSession() {
    if (!window.isSecureContext || !window.crypto || !window.crypto.subtle) {
      throw new Error('Web Crypto недоступен. Откройте приложение через http://localhost.');
    }
    const pinnedKey = window.CHANNEL_SERVER_PUBLIC_KEY_SPKI_B64;
    if (typeof pinnedKey !== 'string' || pinnedKey.length === 0) {
      throw new Error('публичный ключ сервера не закреплён. Выполните security/init-channel.ps1.');
    }

    const clientRandom = crypto.getRandomValues(new Uint8Array(32));
    const clientEphemeral = await crypto.subtle.generateKey(
      {name: 'ECDH', namedCurve: 'P-256'}, true, ['deriveBits']
    );
    const clientPublicBytes = new Uint8Array(
      await crypto.subtle.exportKey('raw', clientEphemeral.publicKey)
    );

    const handshakeResponse = await fetch(handshakePath, {
      method: 'POST',
      headers: {'Content-Type': 'application/json', 'Accept': 'application/json'},
      cache: 'no-store',
      credentials: 'same-origin',
      redirect: 'error',
      body: JSON.stringify({
        client_random: toBase64(clientRandom),
        client_public_key: toBase64(clientPublicBytes)
      })
    });
    if (!handshakeResponse.ok) {
      throw new Error('сервер отклонил рукопожатие (HTTP ' + handshakeResponse.status + ')');
    }
    const handshake = await handshakeResponse.json();
    const sessionID = handshake.session_id;
    const serverRandom = fromBase64(handshake.server_random);
    const serverPublicBytes = fromBase64(handshake.server_public_key);
    const signature = fromBase64(handshake.signature);
    if (serverRandom.length !== 32 || serverPublicBytes.length !== 65 || signature.length !== 64) {
      throw new Error('сервер прислал некорректные параметры рукопожатия');
    }
    const sessionIDBytes = fromHex(sessionID);
    if (sessionIDBytes.length !== 32) {
      throw new Error('сервер прислал некорректный идентификатор сессии');
    }

    const transcript = concatBytes(
      encoder.encode(protocolLabel + '\0'),
      clientRandom,
      serverRandom,
      clientPublicBytes,
      serverPublicBytes,
      sessionIDBytes
    );
    const transcriptHash = await sha256(transcript);

    const signingKey = await crypto.subtle.importKey(
      'spki', fromBase64(pinnedKey),
      {name: 'ECDSA', namedCurve: 'P-256'}, false, ['verify']
    );
    const signatureValid = await crypto.subtle.verify(
      {name: 'ECDSA', hash: 'SHA-256'}, signingKey, signature, transcript
    );
    if (!signatureValid) {
      throw new Error('подпись сервера не прошла проверку: соединение отклонено');
    }

    const serverEphemeralPublic = await crypto.subtle.importKey(
      'raw', serverPublicBytes,
      {name: 'ECDH', namedCurve: 'P-256'}, false, []
    );
    const sharedSecret = new Uint8Array(await crypto.subtle.deriveBits(
      {name: 'ECDH', public: serverEphemeralPublic}, clientEphemeral.privateKey, 256
    ));
    const hkdfKey = await crypto.subtle.importKey(
      'raw', sharedSecret, 'HKDF', false, ['deriveBits']
    );
    const salt = concatBytes(clientRandom, serverRandom);
    const info = concatBytes(
      encoder.encode(protocolLabel + ' key schedule\0'), transcriptHash
    );
    const material = new Uint8Array(await crypto.subtle.deriveBits({
      name: 'HKDF', hash: 'SHA-256', salt, info
    }, hkdfKey, 152 * 8));
    if (material.length !== 152) {
      throw new Error('не удалось вывести ключи защищённого канала');
    }

    const clientFinishedKey = material.slice(0, 32);
    const serverFinishedKey = material.slice(32, 64);
    const clientWriteKey = await crypto.subtle.importKey(
      'raw', material.slice(64, 96), {name: 'AES-GCM'}, false, ['encrypt']
    );
    const clientWriteIV = material.slice(96, 108);
    const serverWriteKey = await crypto.subtle.importKey(
      'raw', material.slice(108, 140), {name: 'AES-GCM'}, false, ['decrypt']
    );
    const serverWriteIV = material.slice(140, 152);

    const clientFinished = await hmacSHA256(
      clientFinishedKey, concatBytes(encoder.encode('client finished'), transcriptHash)
    );
    const finishResponse = await fetch(finishPath, {
      method: 'POST',
      headers: {'Content-Type': 'application/json', 'Accept': 'application/json'},
      cache: 'no-store',
      credentials: 'same-origin',
      redirect: 'error',
      body: JSON.stringify({session_id: sessionID, verify: toBase64(clientFinished)})
    });
    if (!finishResponse.ok) {
      throw new Error('сервер не подтвердил Finished (HTTP ' + finishResponse.status + ')');
    }
    const finished = await finishResponse.json();
    const serverFinished = fromBase64(finished.verify);
    const serverFinishedHMACKey = await crypto.subtle.importKey(
      'raw', serverFinishedKey, {name: 'HMAC', hash: 'SHA-256'}, false, ['verify']
    );
    const serverFinishedValid = await crypto.subtle.verify(
      'HMAC', serverFinishedHMACKey, serverFinished,
      concatBytes(encoder.encode('server finished'), transcriptHash)
    );
    if (!serverFinishedValid) {
      throw new Error('Finished сервера не прошёл проверку');
    }

    session = {
      id: sessionID,
      clientWriteKey,
      clientWriteIV,
      serverWriteKey,
      serverWriteIV,
      sendSequence: 0n,
      receiveSequence: 0n
    };
  }

  async function performRequest(target, method, headers, body) {
    if (!session) await establishSession();
    const currentSession = session;
    const sequence = currentSession.sendSequence;
    const requestPayload = encoder.encode(JSON.stringify({
      method,
      target,
      headers,
      body
    }));
    const encryptedRequest = await crypto.subtle.encrypt({
      name: 'AES-GCM',
      iv: makeNonce(currentSession.clientWriteIV, sequence),
      additionalData: makeAAD(currentSession.id, 'client-to-server', sequence),
      tagLength: 128
    }, currentSession.clientWriteKey, requestPayload);
    currentSession.sendSequence += 1n;

    try {
      const messageResponse = await fetch(messagePath, {
        method: 'POST',
        headers: {'Content-Type': 'application/json', 'Accept': 'application/json'},
        cache: 'no-store',
        credentials: 'same-origin',
        redirect: 'error',
        body: JSON.stringify({
          session_id: currentSession.id,
          sequence: sequence.toString(),
          ciphertext: toBase64(new Uint8Array(encryptedRequest))
        })
      });
      if (!messageResponse.ok) {
        throw new Error('сервер отклонил зашифрованную запись (HTTP ' + messageResponse.status + ')');
      }
      const envelope = await messageResponse.json();
      if (envelope.session_id !== currentSession.id ||
          envelope.sequence !== currentSession.receiveSequence.toString()) {
        throw new Error('нарушен порядок записей защищённого канала');
      }
      const encryptedResponse = fromBase64(envelope.ciphertext);
      const decryptedResponse = await crypto.subtle.decrypt({
        name: 'AES-GCM',
        iv: makeNonce(currentSession.serverWriteIV, currentSession.receiveSequence),
        additionalData: makeAAD(currentSession.id, 'server-to-client', currentSession.receiveSequence),
        tagLength: 128
      }, currentSession.serverWriteKey, encryptedResponse);
      const responsePayload = JSON.parse(decoder.decode(decryptedResponse));
      currentSession.receiveSequence += 1n;
      if (!Number.isInteger(responsePayload.status) || responsePayload.status < 100 || responsePayload.status > 599) {
        throw new Error('сервер прислал некорректный защищённый ответ');
      }
      return {
        status: responsePayload.status,
        headers: responsePayload.headers || {},
        body: decoder.decode(fromBase64(responsePayload.body || ''))
      };
    } catch (error) {
      // A sequence number or an authenticated record may have been consumed
      // by the server. Never retry an application operation on this session.
      if (session === currentSession) session = null;
      throw error;
    }
  }

  function request(target, method = 'GET', headers = {}, body = '') {
    // The per-session sequence counters require deterministic record order.
    const operation = requestQueue.then(
      () => performRequest(target, method, headers, body),
      () => performRequest(target, method, headers, body)
    );
    requestQueue = operation.catch(() => undefined);
    return operation;
  }

  function close() {
    session = null;
  }

  return {request, close};
})();
