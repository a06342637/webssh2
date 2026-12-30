const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const appSource = fs.readFileSync(path.join(__dirname, '..', 'public', 'static', 'js', 'app.js'), 'utf8');
const rdpSource = fs.readFileSync(path.join(__dirname, '..', 'public', 'static', 'js', 'rdp.js'), 'utf8');
const shareSource = fs.readFileSync(path.join(__dirname, '..', 'public', 'static', 'js', 'share.js'), 'utf8');
const styleSource = fs.readFileSync(path.join(__dirname, '..', 'public', 'static', 'css', 'style.css'), 'utf8');
const indexSource = fs.readFileSync(path.join(__dirname, '..', 'public', 'index.html'), 'utf8');
const composeSource = fs.readFileSync(path.join(__dirname, '..', 'docker-compose.yml'), 'utf8');
const setupSource = fs.readFileSync(path.join(__dirname, '..', 'setup.sh'), 'utf8');
const updateScriptSource = fs.readFileSync(path.join(__dirname, '..', 'update.sh'), 'utf8');

function extractFunction(name, source = appSource) {
    const start = source.indexOf('function ' + name + '(');
    assert.notEqual(start, -1, 'missing function ' + name);
    const open = source.indexOf('{', start);
    let depth = 0;
    let quote = '';
    let escaped = false;
    let lineComment = false;
    let blockComment = false;
    let regex = false;
    let regexClass = false;
    for (let i = open; i < source.length; i++) {
        const ch = source[i];
        const next = source[i + 1];
        if (lineComment) {
            if (ch === '\n') lineComment = false;
            continue;
        }
        if (blockComment) {
            if (ch === '*' && next === '/') {
                blockComment = false;
                i++;
            }
            continue;
        }
        if (regex) {
            if (escaped) {
                escaped = false;
                continue;
            }
            if (ch === '\\') {
                escaped = true;
                continue;
            }
            if (ch === '[') regexClass = true;
            else if (ch === ']') regexClass = false;
            else if (ch === '/' && !regexClass) regex = false;
            continue;
        }
        if (quote) {
            if (escaped) escaped = false;
            else if (ch === '\\') escaped = true;
            else if (ch === quote) quote = '';
            continue;
        }
        if (ch === '/' && next === '/') {
            lineComment = true;
            i++;
            continue;
        }
        if (ch === '/' && next === '*') {
            blockComment = true;
            i++;
            continue;
        }
        if (ch === '/') {
            let previousIndex = i - 1;
            while (previousIndex >= open && /\s/.test(source[previousIndex])) previousIndex--;
            const previous = previousIndex >= open ? source[previousIndex] : '';
            if (!previous || /[\(\[\{=,:;!?&|+\-*%^~<>]/.test(previous)) {
                regex = true;
                regexClass = false;
                escaped = false;
                continue;
            }
        }
        if (ch === '"' || ch === "'" || ch === '`') {
            quote = ch;
            continue;
        }
        if (ch === '{') depth++;
        if (ch === '}' && --depth === 0) return source.slice(start, i + 1);
    }
    throw new Error('unterminated function ' + name);
}

function loadFunctions(names, sandbox, source = appSource) {
    vm.createContext(sandbox);
    vm.runInContext(names.map((name) => extractFunction(name, source)).join('\n'), sandbox);
    return sandbox;
}

function deferred() {
    let resolve;
    let reject;
    const promise = new Promise((res, rej) => {
        resolve = res;
        reject = rej;
    });
    return { promise, resolve, reject };
}

function flushPromises() {
    return new Promise((resolve) => setImmediate(resolve));
}

test('Docker deployment defaults to loopback bind address for reverse-proxy HTTPS hardening', () => {
    assert.match(composeSource, /\$\{BIND_ADDRESS:-127\.0\.0\.1\}:\$\{PORT:-8008\}/);
    assert.match(setupSource, /\[回车\]=监听所有网卡/);
    assert.match(setupSource, /else\s+\n?\s*BIND_ADDRESS=0\.0\.0\.0/);
});

test('account-required SSH and SFTP access is the hardened deployment default and remains configurable', () => {
    assert.match(composeSource, /WEBSSH_REQUIRE_ACCOUNT=\$\{WEBSSH_REQUIRE_ACCOUNT:-true\}/);
    assert.match(setupSource, /是否禁止游客直接连接 SSH\/SFTP/);
    assert.match(setupSource, /WEBSSH_REQUIRE_ACCOUNT=%s/);
    assert.match(appSource, /var requireGatewayAccount = false;/);
    assert.match(appSource, /requireGatewayAccount = !!\(cfg && cfg\.requireAccount === true\);/);
});

test('local script timestamps stay monotonic even when the wall clock is behind', () => {
    const storage = new Map([['updated', '5000']]);
    const sandbox = loadFunctions(
        ['getScriptUpdatedAt', 'setScriptUpdatedAt', 'touchScriptUpdatedAt'],
        {
            SBK_UPDATED: 'updated',
            scriptStorageGet: (key) => storage.get(key),
            scriptStorageSet: (key, value) => { storage.set(key, value); return true; },
        },
    );

    assert.equal(sandbox.touchScriptUpdatedAt(1000), 5001);
    assert.equal(storage.get('updated'), '5001');
    assert.equal(sandbox.touchScriptUpdatedAt(9000), 9000);
    assert.equal(storage.get('updated'), '9000');

    // Server timestamps are deliberately accepted exactly after a successful
    // pull/push; the next local edit advances from that server baseline.
    assert.equal(sandbox.setScriptUpdatedAt(3000), 3000);
    assert.equal(sandbox.touchScriptUpdatedAt(1000), 3001);
});

test('a cloud response cannot overwrite edits made while its request was in flight', async () => {
    const request = deferred();
    const state = {
        updatedAt: 1,
        scripts: [{ name: 'old', cmd: 'old' }],
        categories: [{ id: 'ops', name: 'Ops' }],
    };
    const storageValue = (key) => key === 'scripts' ? JSON.stringify(state.scripts) : JSON.stringify(state.categories);
    let saveCalls = 0;
    let retryDelay = null;
    const sandbox = loadFunctions(
        ['captureScriptSyncSnapshot', 'scriptSyncSnapshotIsCurrent', 'syncScriptBookmarks'],
        {
            currentAccount: { username: 'admin' },
            scriptSyncGeneration: 0,
            scriptAccountName: (account) => account && account.username || '',
            getScriptRevision: () => 0,
            scriptStorageGet: storageValue,
            loadSortedScriptBookmarks: () => structuredClone(state.scripts),
            loadScriptCategories: () => structuredClone(state.categories),
            getScriptUpdatedAt: () => state.updatedAt,
            SBK: 'scripts',
            SCAT: 'categories',
            safeStorageGet: storageValue,
            apiJSON: () => request.promise,
            setCloudStatus: () => {},
            syncLocalScriptsIfLogged: (delay) => { retryDelay = delay; },
            normalizeCloudScripts: (items) => items,
            normalizeScriptCategories: (items) => items,
            cleanScriptCategoryReferences: () => 0,
            saveScriptCategoriesData: () => { saveCalls++; },
            saveScriptBookmarksData: () => { saveCalls++; },
            mergeScriptBookmarksIncremental: () => { saveCalls++; return { scripts: [], added: 0 }; },
            renderScriptBookmarks: () => {},
            renderCategoryManager: () => {},
            updateScriptManagerSummary: () => {},
            updateAccountUI: () => {},
            showToast: () => {},
            openAuthModal: () => {},
        },
    );

    sandbox.syncScriptBookmarks('pull', true);
    state.updatedAt = 2;
    state.scripts = [{ name: 'new local edit', cmd: 'do-not-lose-me' }];
    request.resolve({ data: { mode: 'pull', updatedAt: 10, scripts: [{ name: 'cloud', cmd: 'old' }], categories: [] } });
    await flushPromises();

    assert.equal(saveCalls, 0);
    assert.equal(retryDelay, 0);
});

test('an older cloud request cannot apply after a newer request', async () => {
    const requests = [deferred(), deferred()];
    const state = { updatedAt: 7, scripts: [], categories: [] };
    let requestIndex = 0;
    let applied = 0;
    const sandbox = loadFunctions(
        ['captureScriptSyncSnapshot', 'scriptSyncSnapshotIsCurrent', 'syncScriptBookmarks'],
        {
            currentAccount: { username: 'admin' },
            scriptSyncGeneration: 0,
            scriptAccountName: (account) => account && account.username || '',
            getScriptRevision: () => 0,
            scriptStorageGet: (key) => key === 'scripts' ? JSON.stringify(state.scripts) : JSON.stringify(state.categories),
            loadSortedScriptBookmarks: () => structuredClone(state.scripts),
            loadScriptCategories: () => structuredClone(state.categories),
            getScriptUpdatedAt: () => state.updatedAt,
            SBK: 'scripts',
            SCAT: 'categories',
            safeStorageGet: (key) => key === 'scripts' ? JSON.stringify(state.scripts) : JSON.stringify(state.categories),
            apiJSON: () => requests[requestIndex++].promise,
            setCloudStatus: () => {},
            syncLocalScriptsIfLogged: () => {},
            normalizeCloudScripts: (items) => items,
            normalizeScriptCategories: (items) => items,
            cleanScriptCategoryReferences: () => 0,
            saveScriptCategoriesData: () => {},
            saveScriptBookmarksData: () => {},
            saveScriptWorkspaceAtomically: () => { applied++; return true; },
            refreshActiveScriptWorkspaceUI: () => {},
            renderScriptBookmarks: () => {},
            renderCategoryManager: () => {},
            updateScriptManagerSummary: () => {},
            updateAccountUI: () => {},
            showToast: () => {},
            openAuthModal: () => {},
        },
    );

    sandbox.syncScriptBookmarks('auto', true);
    sandbox.syncScriptBookmarks('auto', true);
    requests[1].resolve({ data: { mode: 'same', updatedAt: 7, scripts: [], categories: [] } });
    await flushPromises();
    requests[0].resolve({ data: { mode: 'pull', updatedAt: 8, scripts: [{ name: 'stale', cmd: 'stale' }], categories: [] } });
    await flushPromises();

    assert.equal(applied, 1);
});

test('SAVE_PASS=false omits prepared bookmark passwords and purges old stored passwords', () => {
    let bookmarkDraft;
    const elements = {
        hostname: { value: 'ssh.example.com' },
        port: { value: '22' },
        username: { value: 'root' },
        password: { value: 'super-secret' },
    };
    const sandbox = loadFunctions(
        ['saveConnBookmark', 'applyPasswordStoragePolicy'],
        {
            CBK: 'connection-bookmarks',
            savePasswords: false,
            document: {
                getElementById: (id) => elements[id],
                querySelector: () => ({ dataset: { tab: 'password' } }),
            },
            parseHostPortInput: (host, port) => ({ host, port: Number(port) }),
            formatHostForInput: (host) => host,
            loadBM: () => [],
            openConnBookmarkModal: (bookmarkId, draft) => { bookmarkDraft = draft; },
            renderConnBookmarks: () => {},
            showToast: () => {},
            safeStorageSet: () => {},
            safeStorageGet: () => null,
            PROXY_KEY: 'proxy',
            loadProxyConfig: () => {},
        },
    );

    sandbox.saveConnBookmark();
    assert.equal(Object.hasOwn(bookmarkDraft, 'password'), false);

    let persisted;
    sandbox.loadBM = () => [{ hostname: 'old.example', password: 'old-secret' }];
    sandbox.safeStorageSet = (key, value) => { persisted = JSON.parse(value); };
    sandbox.applyPasswordStoragePolicy(false);
    assert.equal(Object.hasOwn(persisted[0], 'password'), false);

    sandbox.savePasswords = true;
    sandbox.loadBM = () => [];
    sandbox.saveConnBookmark();
    assert.equal(bookmarkDraft.password, 'super-secret');
});

test('RDP bookmarks expose the password panel even while SSH key authentication is selected', () => {
    assert.match(styleSource, /body\.proto-rdp #passwordAuth\s*\{[^}]*display:\s*flex/);
    assert.match(styleSource, /body\.proto-rdp \.ssh-only\s*\{[^}]*display:\s*none\s*!important/);
});

test('SAVE_PASS=false also strips a remembered SOCKS5 password', () => {
    let persistedProxy;
    const proxyPassword = { value: 'legacy-proxy-secret' };
    const sandbox = loadFunctions(
        ['applyPasswordStoragePolicy'],
        {
            CBK: 'connection-bookmarks',
            PROXY_KEY: 'proxy',
            savePasswords: true,
            loadBM: () => [],
            safeStorageGet: (key) => key === 'proxy' ? JSON.stringify({ host: 'proxy.example', pass: 'legacy-proxy-secret' }) : null,
            safeStorageSet: (key, value) => { if (key === 'proxy') persistedProxy = JSON.parse(value); },
            loadProxyConfig: () => {},
            document: { getElementById: (id) => id === 'proxyPass' ? proxyPassword : null },
        },
    );

    sandbox.applyPasswordStoragePolicy(false);
    assert.equal(Object.hasOwn(persistedProxy, 'pass'), false);
    assert.equal(proxyPassword.value, '');
});

test('password retry preserves the session proxy and trust scope', () => {
    const original = {
        hostname: 'old.example', port: 22, username: 'root', logintype: 0, password: 'old',
        proxyHost: 'proxy.example', proxyPort: 1080, proxyUser: 'puser', proxyPass: 'ppass',
        trustScope: 'a'.repeat(32),
    };
    const session = {
        sshInfo: Buffer.from(JSON.stringify(original), 'utf8').toString('base64'),
        ws: null,
        authRetry: {},
    };
    const fields = {
        retryHost: { value: 'new.example' }, retryPort: { value: '2222' },
        retryUser: { value: '  deploy  ' }, retryPass: { value: '  new-password  ' },
    };
    const sandbox = loadFunctions(
        ['decodeSSHInfoPayload', 'encodeSSHInfoPayload', 'trimCredentialValue', 'submitSSHAuthRetry'],
        {
            getActiveSSHAuthRetrySession: () => session,
            parseHostPortInput: (host, port) => ({ host, port: Number(port) }),
            formatHostForInput: (host) => host,
            document: { getElementById: (id) => fields[id] },
            invalidateSessionConnection: () => {}, hideSSHAuthRetryModal: () => {},
            renderTabs: () => {}, showToast: () => {}, startSessionConnection: () => {},
            buildSSHInfoDirect: () => { throw new Error('fallback should not be used'); },
            setSSHAuthRetryError: (message) => { throw new Error(message); },
            atob, btoa, escape, unescape, encodeURIComponent, decodeURIComponent,
        },
    );

    sandbox.submitSSHAuthRetry();
    const updated = JSON.parse(Buffer.from(session.sshInfo, 'base64').toString('utf8'));
    assert.equal(updated.hostname, 'new.example');
    assert.equal(updated.port, 2222);
    assert.equal(updated.password, 'new-password');
    assert.equal(updated.proxyPass, 'ppass');
    assert.equal(updated.trustScope, 'a'.repeat(32));
});

test('an SFTP response from another tab cannot repaint the active tab', async () => {
    const requests = [deferred(), deferred()];
    let requestIndex = 0;
    const elements = {
        sftpPath: { value: '' },
        sftpBody: { innerHTML: '' },
    };
    const first = { id: 'first', sshInfo: 'first-info', sftpSessionId: 'sftp-first', sftpPath: '/', _sftpListGeneration: 0, _sftpDirectoryCache: Object.create(null), _sftpDirectoryCacheOrder: [], _connected: true };
    const second = { id: 'second', sshInfo: 'second-info', sftpSessionId: 'sftp-second', sftpPath: '/', _sftpListGeneration: 0, _sftpDirectoryCache: Object.create(null), _sftpDirectoryCacheOrder: [], _connected: true };
    const sandbox = loadFunctions(
        ['getActiveSession', 'getSftpDirectoryCache', 'rememberSftpDirectory', 'applySftpDirectoryCache', 'abortSessionController', 'cancelSessionSftpBrowsing', 'requestWasAborted', 'normalizeSftpDir', 'filterSftpList', 'syncSftpSearchControls', 'renderSftpList', 'sftpLoad'],
        {
            sessions: [first, second], activeIdx: 0,
            document: { getElementById: (id) => elements[id] },
            fetch: () => requests[requestIndex++].promise,
            AbortController, Date, SFTP_DIRECTORY_CACHE_LIMIT: 24, SFTP_DIRECTORY_CACHE_FRESH_MS: 8000,
            esc: (value) => String(value), escAttr: (value) => String(value), JSON,
        },
    );

    sandbox.sftpLoad('/first', first);
    sandbox.cancelSessionSftpBrowsing(first);
    sandbox.activeIdx = 1;
    sandbox.sftpLoad('/second', second);
    requests[0].resolve({ json: async () => ({ Msg: 'success', Data: { path: '/stale', list: [] } }) });
    await flushPromises();
    assert.notEqual(elements.sftpPath.value, '/stale');
    requests[1].resolve({ json: async () => ({ Msg: 'success', Data: { path: '/second', list: [] } }) });
    await flushPromises();
    assert.equal(elements.sftpPath.value, '/second');
    assert.match(elements.sftpBody.innerHTML, /空目录/);
});

test('SFTP browsing reuses a tab-scoped server session and a short-lived directory cache', () => {
    const createSource = extractFunction('createSession');
    const loadSource = extractFunction('sftpLoad');
    const warmSource = extractFunction('scheduleSftpWarmup');
    const closeSource = extractFunction('closeSftpSessionPool');
    const cancelSource = extractFunction('cancelSessionSftpRequests');
    assert.match(createSource, /sftpSessionId:\s*newSftpArchiveJobId\(\)/);
    assert.match(loadSource, /sessionId:\s*session\.sftpSessionId/);
    assert.match(loadSource, /getSftpDirectoryCache\(session, path\)/);
    assert.match(loadSource, /Date\.now\(\) - cached\.updatedAt < SFTP_DIRECTORY_CACHE_FRESH_MS/);
    assert.match(loadSource, /session\._sftpWarmPath !== path[\s\S]*abortSessionController\(session, '_sftpWarmController'\)/);
    assert.match(warmSource, /fetch\('\/file\/list'/);
    assert.match(warmSource, /session\._sftpWarmPromise !== warmPromise/);
    assert.match(closeSource, /fetch\('\/file\/session\/close'/);
    assert.match(closeSource, /keepalive:\s*true/);
    assert.match(closeSource, /var sessionId = session\.sftpSessionId/);
    assert.match(closeSource, /session\.sftpSessionId = newSftpArchiveJobId\(\)/);
    assert.match(closeSource, /JSON\.stringify\(\{ sessionId: sessionId \}\)/);
    assert.match(cancelSource, /closeSftpSessionPool\(session\)/);
});

test('SFTP directory cache aliases the requested and resolved home paths and invalidates descendants', () => {
    let now = 1000;
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'rememberSftpDirectory', 'getSftpDirectoryCache', 'applySftpDirectoryCache', 'invalidateSftpDirectoryCache'],
        { Date: { now: () => now }, SFTP_DIRECTORY_CACHE_LIMIT: 24, Object },
    );
    const session = { _sftpDirectoryCache: Object.create(null), _sftpDirectoryCacheOrder: [] };
    const entry = sandbox.rememberSftpDirectory(session, '/', '/home/demo', { home: '/home/demo', list: [{ Name: 'file.txt' }] });
    assert.equal(sandbox.getSftpDirectoryCache(session, '/'), entry);
    assert.equal(sandbox.getSftpDirectoryCache(session, '/home/demo'), entry);
    assert.equal(sandbox.applySftpDirectoryCache(session, entry), true);
    assert.equal(session.sftpPath, '/home/demo');
    assert.equal(session._sftpList[0].Name, 'file.txt');
    now += 1;
    sandbox.rememberSftpDirectory(session, '/home/demo/nested', '/home/demo/nested', { list: [] });
    sandbox.invalidateSftpDirectoryCache(session, '/home/demo', true);
    assert.equal(sandbox.getSftpDirectoryCache(session, '/'), null);
    assert.equal(sandbox.getSftpDirectoryCache(session, '/home/demo'), null);
    assert.equal(sandbox.getSftpDirectoryCache(session, '/home/demo/nested'), null);
});

test('a cached directory navigation invalidates an older in-flight response in the same tab', async () => {
    const request = deferred();
    const elements = { sftpPath: { value: '' }, sftpBody: { innerHTML: '' } };
    const session = {
        id: 'session-1', sshInfo: 'ssh', sftpSessionId: 'sftp-session-1', sftpPath: '/',
        _sftpListGeneration: 0, _sftpDirectoryCache: Object.create(null), _sftpDirectoryCacheOrder: [], _connected: true,
    };
    const sandbox = loadFunctions(
        ['getActiveSession', 'getSftpDirectoryCache', 'rememberSftpDirectory', 'applySftpDirectoryCache', 'abortSessionController', 'requestWasAborted', 'normalizeSftpDir', 'filterSftpList', 'syncSftpSearchControls', 'renderSftpList', 'sftpPageMarkup', 'sftpLoad'],
        {
            sessions: [session], activeIdx: 0,
            document: { getElementById: (id) => elements[id] },
            fetch: () => request.promise,
            AbortController, Date, SFTP_DIRECTORY_CACHE_LIMIT: 24, SFTP_DIRECTORY_CACHE_FRESH_MS: 8000,
            esc: String, escAttr: String, renderSftpRow: (item) => item.Name, JSON,
        },
    );
    const cached = sandbox.rememberSftpDirectory(session, '/cached', '/cached', { list: [{ Name: 'cached.txt', Size: '1B' }] });
    cached.updatedAt = Date.now();
    sandbox.sftpLoad('/slow', session);
    await sandbox.sftpLoad('/cached', session);
    assert.equal(elements.sftpPath.value, '/cached');
    request.resolve({ json: async () => ({ Msg: 'success', Data: { path: '/slow', list: [] } }) });
    await flushPromises();
    assert.equal(elements.sftpPath.value, '/cached');
    assert.equal(session.sftpPath, '/cached');
});

test('SFTP search supports fuzzy keywords and exact full-name matching', () => {
    const sandbox = loadFunctions(['filterSftpList'], {});
    const list = [
        { Name: 'nginx.conf', IsDir: false },
        { Name: 'nginx-sites', IsDir: true },
        { Name: 'README.md', IsDir: false },
        { Name: 'release notes.txt', IsDir: false },
    ];

    assert.deepEqual(
        sandbox.filterSftpList(list, 'NGINX', 'fuzzy').map((item) => item.Name),
        ['nginx.conf', 'nginx-sites'],
    );
    assert.deepEqual(
        sandbox.filterSftpList(list, 'release txt', 'fuzzy').map((item) => item.Name),
        ['release notes.txt'],
    );
    assert.deepEqual(
        sandbox.filterSftpList(list, 'readme.MD', 'exact').map((item) => item.Name),
        ['README.md'],
    );
    assert.equal(sandbox.filterSftpList(list, 'readme', 'exact').length, 0);
});

test('SFTP search UI is session-scoped and clears when navigating to another directory', () => {
    const createSource = extractFunction('createSession');
    const loadSource = extractFunction('sftpLoad');
    const sessions = [{ sftpSearchQuery: '', sftpSearchMode: 'fuzzy' }, { sftpSearchQuery: '', sftpSearchMode: 'fuzzy' }];
    const sandbox = loadFunctions(
        ['getActiveSession', 'setSftpSearchQuery', 'setSftpSearchMode'],
        { sessions, activeIdx: 0, renderSftpList: () => {} },
    );
    sandbox.setSftpSearchQuery('nginx');
    sandbox.setSftpSearchMode('exact');
    sandbox.activeIdx = 1;
    sandbox.setSftpSearchQuery('apache');
    assert.equal(sessions[0].sftpSearchQuery, 'nginx');
    assert.equal(sessions[0].sftpSearchMode, 'exact');
    assert.equal(sessions[1].sftpSearchQuery, 'apache');
    assert.equal(sessions[1].sftpSearchMode, 'fuzzy');

    assert.match(indexSource, /id="sftpSearchInput"[\s\S]*setSftpSearchMode\('fuzzy'\)[\s\S]*setSftpSearchMode\('exact'\)/);
    assert.match(styleSource, /\.sftp-search-bar/);
    assert.match(createSource, /sftpSearchQuery:\s*''/);
    assert.match(createSource, /sftpSearchMode:\s*'fuzzy'/);
    assert.match(loadSource, /if \(previousPath !== path\)[\s\S]*session\.sftpSearchQuery = ''/);
    assert.match(loadSource, /session\._sftpList = \[\]/);
});

test('one-time host-key trust remains available only for the live SSH tab', () => {
    const connectSource = extractFunction('connectSession');
    const reconnectSource = extractFunction('reconnectSshSession');
    assert.match(connectSource, /if \(session\.hostKeyDecision === ['"]replace['"]\) clearHostKeyDecision\(session\);/);
    assert.match(connectSource, /if \(wasConnected && session\.hostKeyDecision\) clearHostKeyDecision\(session\);/);
    assert.match(reconnectSource, /if \(s\.hostKeyDecision\) clearHostKeyDecision\(s\);/);
});

test('terminal close marks the session offline and cancels dependent work', () => {
    const connectSource = extractFunction('connectSession');
    assert.match(connectSource, /session\._connected = false;/);
    assert.match(connectSource, /session\.ws = null;/);
    assert.match(connectSource, /stopServerInfoNetStream\(session\);/);
    assert.match(connectSource, /cancelSessionSftpRequests\(session, false, true\);/);
});

test('terminal admission errors stay visible without success or fallback reconnects', () => {
    const sockets = [], notices = [], output = [];
    const session = { hostname: 'server', term: { cols: 80, rows: 24, onData: () => ({dispose() {}}), write: data => output.push(data) } };
    const sandbox = loadFunctions(['connectSession', 'parseTerminalControlMessage', 'showSshDisconnected', 'clearTerminalInputQueue', 'clearTermWriteQueue', 'flushTermWriteQueue', 'diagnoseClientConnectionError'], {
        sessions: [session], activeIdx: 0, TERMINAL_CONTROL_PREFIX: '__WEBSSH_CONTROL__:',
        WebSocket: function () { this.readyState = 0; sockets.push(this); },
        buildTerminalWebSocketURL: (cols, rows, fallback) => fallback ? 'ws://fallback/term' : 'ws://direct/term',
        stopTopbarMetricsPolling() {}, stopServerInfoNetStream() {}, cancelSessionSftpRequests() {},
        handleRemoteEditorsSessionDisconnected() {}, addEventListener() {},
        renderTabs() {}, renderTermConnBanner() {}, showLoginDiagnosis() {}, hideLoginDiagnosis() {}, cancelSessionAutoReconnect() {},
        setTimeout: () => 1, clearTimeout() {},
        showToast: (message, kind) => notices.push({message, kind}),
    });
    sandbox.connectSession(session);
    sockets[0].onmessage({data:'__WEBSSH_CONTROL__:' + JSON.stringify({type:'connection-error',message:'SSH 终端数量已达上限'})});
    sockets[0].onclose();
    assert.equal(sockets.length, 1);
    assert.equal(session._connected, false);
    assert.equal(session.ws, null);
    assert.equal(output.length, 1);
    assert.equal(output[0].split('当前 SSH 已断开').length - 1, 1);
    assert.equal(session._connectionState, 'disconnected');
    assert.deepEqual(notices, [{message:'server 连接失败：SSH 终端数量已达上限',kind:'error'}]);
});

test('credential-bearing path login is gated behind an explicit server flag', () => {
    const source = extractFunction('parseUrlLogin');
    assert.match(source, /allowLegacyPathLogin\s*\?\s*parseUrlLoginPath/);
    assert.match(appSource, /var allowLegacyPathLogin = false/);
});

test('corrupt connection bookmarks do not block script cloud sync', () => {
    const storage = new Map([
        ['connection-bookmarks', '{bad json'],
        ['scripts', '[]'],
        ['categories', '[]'],
    ]);
    const sandbox = loadFunctions(
        ['safeStorageGet', 'storageReadIsUnavailable', 'scriptAccountName', 'scriptStorageKey', 'isScriptStorageBaseKey', 'activeStorageKey', 'markScriptStorageCorrupt', 'loadBM', 'isScriptStorageCorrupt'],
        {
            localStorage: { getItem: (key) => storage.has(key) ? storage.get(key) : null },
            storageReadFailed: {}, scriptStorageCorrupt: {}, currentAccount: null,
            CBK: 'connection-bookmarks', SBK: 'scripts', SCAT: 'categories',
            SBK_UPDATED: 'updated', SBK_REVISION: 'revision',
        },
    );

    assert.deepEqual(Array.from(sandbox.loadBM('connection-bookmarks')), []);
    assert.equal(sandbox.isScriptStorageCorrupt(), false);
    storage.set('scripts', '{}');
    assert.deepEqual(Array.from(sandbox.loadBM('scripts')), []);
    assert.equal(sandbox.isScriptStorageCorrupt(), true);
});

test('script workspace writes roll back if a later localStorage write fails', () => {
    const storage = new Map([
        ['scripts', '[{"name":"old","cmd":"old"}]'],
        ['categories', '[]'],
        ['updated', '9'],
        ['revision', '3'],
    ]);
    let failed = false;
    const sandbox = loadFunctions(
        ['saveScriptWorkspaceAtomically'],
        {
            SBK: 'scripts', SCAT: 'categories', SBK_UPDATED: 'updated', SBK_REVISION: 'revision',
            activeStorageKey: (key) => key,
            safeStorageGet: (key, fallback) => storage.has(key) ? storage.get(key) : fallback,
            storageReadIsUnavailable: () => false,
            getScriptUpdatedAt: () => Number(storage.get('updated')),
            normalizeScriptCategories: (items) => items,
            safeStorageSet: (key, value) => {
                if (key === 'updated' && !failed) { failed = true; return false; }
                storage.set(key, value);
                return true;
            },
            safeStorageRemove: (key) => { storage.delete(key); return true; },
            Date, JSON, isFinite,
        },
    );

    assert.equal(sandbox.saveScriptWorkspaceAtomically([{ name: 'new', cmd: 'new' }], [{ id: 'ops', name: 'Ops' }], 10, 3, false), false);
    assert.equal(storage.get('scripts'), '[{"name":"old","cmd":"old"}]');
    assert.equal(storage.get('categories'), '[]');
    assert.equal(storage.get('updated'), '9');
    assert.equal(storage.get('revision'), '3');
});

test('gateway-required deployments stop before opening a terminal socket', () => {
    let modalOpened = 0;
    let connected = 0;
    const sandbox = loadFunctions(
        ['ensureGatewayAccount', 'startSessionConnection'],
        {
            requireGatewayAccount: true, currentAccount: null,
            openAuthModal: () => { modalOpened++; }, showToast: () => {},
            connectSession: () => { connected++; },
            document: { visibilityState: 'hidden' }, setTimeout: (fn) => fn(),
        },
    );
    const session = { fitAddon: { fit: () => {} } };
    assert.equal(sandbox.startSessionConnection(session), false);
    assert.equal(modalOpened, 1);
    assert.equal(connected, 0);
});

test('guest-enabled deployments open the terminal without a bookmark account', () => {
    let modalOpened = 0;
    let connected = 0;
    const sandbox = loadFunctions(
        ['ensureGatewayAccount', 'startSessionConnection'],
        {
            requireGatewayAccount: false, currentAccount: null, sessions: [],
            openAuthModal: () => { modalOpened++; }, showToast: () => {},
            connectSession: () => { connected++; },
            document: { visibilityState: 'hidden' }, setTimeout: (fn) => fn(),
        },
    );
    const session = { fitAddon: { fit: () => {} } };
    sandbox.sessions.push(session);
    assert.equal(sandbox.startSessionConnection(session), true);
    assert.equal(modalOpened, 0);
    assert.equal(connected, 1);
});

test('SSH close appends one concise red notice without changing another session', () => {
    const output = [];
    const current = { _connected: true, _connectGeneration: 2, term: { write(text, done) { output.push(text); done(); }, scrollToBottom() {} } };
    const other = { _connected: true, _connectionState: 'connected' };
    const sandbox = loadFunctions(['showSshDisconnected', 'clearTerminalInputQueue'], { sessions: [current, other], renderTabs() {}, clearTimeout() {} });
    sandbox.showSshDisconnected(current);
    sandbox.showSshDisconnected(current);
    assert.equal(output.length, 1);
    assert.equal(output[0].split('当前 SSH 已断开，按回车自动重新连接。').length - 1, 1);
    assert.equal(output[0].split('\x1b[0;38;2;255;77;79m').length - 1, 1);
    assert.equal(other._connected, true);
    assert.equal(other._connectionState, 'connected');
});

test('Enter reconnects its own SSH session once and is never sent during reconnect', () => {
    const session = { _connectionState: 'disconnected', term: { getSelection: () => '' } };
    const attempts = [];
    const sandbox = loadFunctions(['handleTerminalKey'], { reconnectSshSession(target) { attempts.push(target); target._connectionState = 'connecting'; } });
    const event = { type: 'keydown', key: 'Enter', preventDefault() {}, stopPropagation() {} };
    assert.equal(sandbox.handleTerminalKey(session, event), false);
    assert.equal(sandbox.handleTerminalKey(session, { ...event, repeat: true }), false);
    assert.equal(sandbox.handleTerminalKey(session, event), false);
    assert.deepEqual(attempts, [session]);
});

test('Ctrl+C copies offline history while an unselected Ctrl+C remains a remote interrupt', () => {
    let selection = 'offline history';
    const copied = [];
    const session = { _connectionState: 'disconnected', term: { getSelection: () => selection } };
    const sandbox = loadFunctions(['handleTerminalKey'], { copyTextToClipboard(text) { copied.push(text); }, clearTimeout() {}, showToast() {} });
    const event = { type: 'keydown', key: 'c', ctrlKey: true, preventDefault() {}, stopPropagation() {} };
    assert.equal(sandbox.handleTerminalKey(session, event), false);
    assert.deepEqual(copied, ['offline history']);
    selection = ''; session._connectionState = 'connected';
    assert.equal(sandbox.handleTerminalKey(session, event), true);
});

test('auto-copy coalesces drag selections and remains installed while SSH is offline', () => {
    let onChange, selection = '', installs = 0;
    const timers = new Map(), copied = [];
    let nextTimer = 0;
    const session = { _connected: false, term: { getSelection: () => selection, onSelectionChange(fn) { installs++; onChange = fn; return {}; } } };
    const sandbox = loadFunctions(['setupAutoCopy'], { sessions: [session], activeIdx: 0,
        setTimeout(fn) { timers.set(++nextTimer, fn); return nextTimer; }, clearTimeout(id) { timers.delete(id); }, copyTextToClipboard(text) { copied.push(text); } });
    sandbox.setupAutoCopy(session);
    sandbox.setupAutoCopy(session);
    for (let i = 0; i < 100; i++) { selection = 'selected ' + i; onChange(); }
    assert.equal(installs, 1); assert.equal(timers.size, 1); assert.equal(copied.length, 0);
    [...timers.values()][0]();
    assert.deepEqual(copied, ['selected 99']);
});

test('large SSH paste yields, preserves Unicode and keeps subsequent keystrokes in order', () => {
    const frames = [], timers = new Map(); let nextTimer = 0;
    const session = { ws: { readyState: 1, bufferedAmount: 0, send(data) { frames.push(Buffer.from(data)); } } };
    const sandbox = loadFunctions(['sendTerminalInput', 'flushTerminalInput', 'clearTerminalInputQueue'], { _termEncoder: new TextEncoder(),
        setTimeout(fn) { timers.set(++nextTimer, fn); return nextTimer; }, clearTimeout(id) { timers.delete(id); } });
    const text = 'x'.repeat(16383) + '😀' + '\x1b[200~' + '中文\n'.repeat(120000) + '\x1b[201~';
    assert.equal(sandbox.sendTerminalInput(session, text), true);
    assert.ok(Buffer.concat(frames).length < Buffer.byteLength(text), 'first paste batch must yield');
    assert.equal(sandbox.sendTerminalInput(session, 'tail\r'), true);
    while (timers.size) { const [id, fn] = timers.entries().next().value; timers.delete(id); fn(); }
    assert.equal(Buffer.concat(frames).toString(), text + 'tail\r');
    assert.ok(frames.every(frame => frame.length <= 65536));
    assert.equal(session._inputQueue, null);
});

test('queued SSH paste honors backpressure and is discarded when its socket changes', () => {
    const oldFrames = [], newFrames = [], timers = new Map(); let nextTimer = 0;
    const socket = { readyState: 1, bufferedAmount: 300000, send(data) { oldFrames.push(data); } };
    const session = { ws: socket };
    const sandbox = loadFunctions(['sendTerminalInput', 'flushTerminalInput', 'clearTerminalInputQueue'], { _termEncoder: new TextEncoder(),
        setTimeout(fn) { timers.set(++nextTimer, fn); return nextTimer; }, clearTimeout(id) { timers.delete(id); } });
    sandbox.sendTerminalInput(session, 'old paste');
    assert.equal(oldFrames.length, 0);
    session.ws = { readyState: 1, bufferedAmount: 0, send(data) { newFrames.push(data); } };
    sandbox.flushTerminalInput(session);
    assert.equal(session._inputQueue, null); assert.equal(timers.size, 0); assert.equal(newFrames.length, 0);
    sandbox.sendTerminalInput(session, 'new key');
    assert.equal(Buffer.from(newFrames[0]).toString(), 'new key');
});

test('a clipboard read that finishes after SSH reconnect never sends text to the new socket', async () => {
    const pending = deferred(), sent = [], notices = [];
    const session = { kind: 'ssh', term: { paste: text => sent.push(text) }, ws: { readyState: 1 }, _connectGeneration: 1 };
    const sandbox = loadFunctions(['termPaste', 'sshSessionCanPaste'], { sessions: [session], activeIdx: 0, hideCtxMenu() {}, sshClipboardReadAvailable: () => true,
        navigator: { clipboard: { readText: () => pending.promise } }, pasteTextToSshSession: (_, text) => sent.push(text), showToast: text => notices.push(text) });
    sandbox.termPaste();
    session.ws = { readyState: 1 }; session._connectGeneration++;
    pending.resolve('stale command\r'); await flushPromises();
    assert.deepEqual(sent, []); assert.match(notices[0], /连接已关闭/);
});

test('background transfers cannot clear the active panel and large queues render one page', () => {
    const active = { _sftpUploads: Array.from({ length: 500 }, (_, id) => ({ id })), _sftpDownloads: [] };
    const background = { _sftpUploads: [{}], _sftpDownloads: [] }, panel = {};
    let rendered = 0;
    const sandbox = loadFunctions(['renderSftpTransfers', 'renderSftpTransfersNow', 'sftpPageMarkup'], {
        document: { getElementById: () => panel }, getActiveSession: () => active,
        renderSftpUploadTransfer: item => { rendered++; return '<div>upload ' + item.id + '</div>'; },
    });
    sandbox.renderSftpTransfers(active);
    assert.equal(rendered, 20); assert.match(panel.innerHTML, /第 1 \/ 25 页/);
    const before = panel.innerHTML;
    sandbox.renderSftpTransfers(background);
    assert.equal(panel.innerHTML, before); assert.equal(rendered, 20);
});

test('directory pagination bounds rows while search covers files on all pages', () => {
    const session = { _sftpListState: 'ready', _sftpList: Array.from({ length: 2000 }, (_, id) => ({ Name: 'file-' + id })), sftpPath: '/' }, body = {};
    const sandbox = loadFunctions(['renderSftpList', 'sftpPageMarkup', 'filterSftpList', 'normalizeSftpDir'], {
        getActiveSession: () => session, document: { getElementById: () => body }, syncSftpSearchControls() {},
        renderSftpRow: item => '<div class="row">' + item.Name + '</div>',
    });
    sandbox.renderSftpList(session);
    assert.equal((body.innerHTML.match(/class="row"/g) || []).length, 100);
    assert.match(body.innerHTML, /第 1 \/ 20 页/);
    session.sftpSearchQuery = 'file-1999'; session.sftpSearchMode = 'exact';
    sandbox.renderSftpList(session);
    assert.match(body.innerHTML, /file-1999/); assert.equal((body.innerHTML.match(/class="row"/g) || []).length, 1);
});

test('late monitor messages and close events cannot change a replacement connection', () => {
    const sockets = [], session = { sshInfo: 'test', _connected: true, _connectGeneration: 1, _lastMetrics: {} };
    let recorded = 0, timers = 0;
    const sandbox = loadFunctions(['startServerInfoNetStream', 'stopServerInfoNetStream', 'mergeNetworkMetrics'], {
        location: { protocol: 'http:', host: 'localhost' }, serverInfoModalIdx: -1, sessions: [session],
        WebSocket: function () { this.readyState = 1; this.close = () => {}; sockets.push(this); },
        recordNetworkSample() { recorded++; }, clearTimeout() {}, setTimeout() { timers++; return 1; },
    });
    sandbox.startServerInfoNetStream(session); const old = sockets[0];
    sandbox.stopServerInfoNetStream(session); session._connectGeneration++;
    sandbox.startServerInfoNetStream(session);
    sockets[1].onmessage({ data: JSON.stringify({ Msg: 'success', Data: { rxRate: 42, updatedAt: 2 } }) });
    old.onmessage({ data: JSON.stringify({ Msg: 'success', Data: { rxRate: 999, updatedAt: 1 } }) }); old.onclose();
    assert.equal(session._lastMetrics.rxRate, 42); assert.equal(session._lastMetrics.updatedAt, 2);
    assert.equal(recorded, 1); assert.equal(timers, 0); assert.equal(session._serverInfoNetWs, sockets[1]);
});

test('file API rejects JSON null instead of throwing an unhandled callback exception', async () => {
    const sandbox = loadFunctions(['remoteEditorRequest'], { fetch: () => Promise.resolve({ ok: true, status: 200, text: () => Promise.resolve('null') }) });
    await assert.rejects(sandbox.remoteEditorRequest('/file/mkdir', {}), error => error.msg === '服务器返回了无效响应');
});

test('script bookmarks and SFTP panels close each other when opened', () => {
    function panel(open) {
        const state = new Set(open ? ['open'] : []);
        return {
            classList: {
                contains: (name) => state.has(name),
                remove: (name) => state.delete(name),
                toggle: (name) => state.has(name) ? (state.delete(name), false) : (state.add(name), true),
            },
            isOpen: () => state.has('open'),
        };
    }
    const scriptDrawer = panel(true);
    const sftpPanel = panel(false);
    let sftpLoads = 0;
    const sandbox = loadFunctions(
        ['toggleScriptDrawer', 'toggleSftp'],
        {
            document: { getElementById: (id) => id === 'scriptDrawer' ? scriptDrawer : sftpPanel },
            sessions: [{ sftpPath: '/tmp' }], activeIdx: 0,
            sftpLoad: () => { sftpLoads++; }, remoteEditorLayerWidth: () => {}, syncTermSize: () => {},
            setTimeout: (fn) => fn(),
        },
    );

    sandbox.toggleSftp();
    assert.equal(scriptDrawer.isOpen(), false);
    assert.equal(sftpPanel.isOpen(), true);
    assert.equal(sftpLoads, 1);

    sandbox.toggleScriptDrawer();
    assert.equal(scriptDrawer.isOpen(), true);
    assert.equal(sftpPanel.isOpen(), false);
});

test('returning from script category management also closes SFTP', () => {
    const source = extractFunction('preserveScriptDrawerAfterCategoryChange');
    assert.match(source, /sftpPanel\.classList\.remove\('open'\)/);
    assert.ok(source.indexOf("sftpPanel.classList.remove('open')") < source.indexOf("drawer.classList.add('open')"));
});

test('terminal direct endpoint fallback tells users it is using the current website', () => {
    assert.doesNotMatch(appSource, /直连通道|兼容线路/);
    assert.match(appSource, /终端专用直连地址不可用，正在改用当前网站连接/);
    assert.match(appSource, /终端专用直连地址响应超时，正在改用当前网站连接/);
});

test('login and new-tab entry points authenticate before creating sessions', () => {
    const loginSource = extractFunction('connectFromLogin');
    const addTabSource = extractFunction('addNewTab');
    assert.match(loginSource, /^function connectFromLogin\(\) \{\s*if \(!ensureGatewayAccount\(\)\) return;/);
    assert.match(addTabSource, /^function addNewTab\(\) \{\s*if \(!ensureGatewayAccount\(\)\) return;/);
});

test('host input splits IPv4/domain ports and preserves bare IPv6', () => {
    const sandbox = loadFunctions(['normalizePortValue', 'parseHostPortInput'], {});
    assert.deepEqual({ ...sandbox.parseHostPortInput('r2.543216.xyz:24391', '3389', 3389) }, { host: 'r2.543216.xyz', port: 24391, explicitPort: true });
    assert.deepEqual({ ...sandbox.parseHostPortInput('203.0.113.9:33901', '3389', 3389) }, { host: '203.0.113.9', port: 33901, explicitPort: true });
    assert.deepEqual({ ...sandbox.parseHostPortInput('rdp.example.com：33903', '3389', 3389) }, { host: 'rdp.example.com', port: 33903, explicitPort: true });
    assert.deepEqual({ ...sandbox.parseHostPortInput('[2001:db8::8]:33902', '3389', 3389) }, { host: '2001:db8::8', port: 33902, explicitPort: true });
    assert.deepEqual({ ...sandbox.parseHostPortInput('2001:db8::8', '3389', 3389) }, { host: '2001:db8::8', port: 3389, explicitPort: false });
});

test('host paste autofill is installed for login and new-tab forms', () => {
    const source = extractFunction('initHostPortAutofill');
    assert.ok(source.includes("['hostname', 'port']"));
    assert.ok(source.includes("['newTabHost', 'newTabPort']"));
    assert.ok(source.includes("addEventListener('paste'"));
});

test('RDP uses stateless credential field and never opens the SSH context menu', () => {
    const requestSource = fs.readFileSync(path.join(__dirname, '..', 'public', 'static', 'js', 'rdp.js'), 'utf8');
    const contextSource = appSource.slice(appSource.indexOf("document.getElementById('terminalContainer').addEventListener('contextmenu'"), appSource.indexOf("document.addEventListener('click', function () { hideCtxMenu();") + 1);
    assert.ok(requestSource.includes('builder.authToken(credentialInfo.credential)'));
    assert.doesNotMatch(requestSource, /credentialInfo.ticket/);
    assert.ok(requestSource.includes('function onContextMenu(e) { e.preventDefault(); e.stopPropagation(); }'));
    assert.ok(contextSource.includes("closest('.rdp-instance')"));
    assert.ok(contextSource.includes("active.kind === 'rdp'"));
});

test('new-tab protocol is locked to the active SSH or RDP session', () => {
    const showSource = extractFunction('showAddTab');
    const submitSource = extractFunction('addNewTab');
    assert.match(appSource, /kind: 'ssh'/);
    assert.ok(showSource.includes('configureAddTabProtocol(sessionConnectionProtocol(active))'));
    assert.ok(submitSource.includes('requiredProtocol = sessionConnectionProtocol(active)'));
    assert.doesNotMatch(indexSource, /data-atproto|switchAddTabProtocol|add-tab-protos/);
});

test('page zoom targets the terminal workspace and login scale remains exact', () => {
    const pageSource = extractFunction('applyPageZoom');
    const cardSource = extractFunction('applyCardScale');
    const fitSource = extractFunction('fitLoginCard');
    assert.ok(indexSource.includes('#terminalView{zoom:'));
    assert.equal(indexSource.includes('body{zoom:'), false);
    assert.ok(pageSource.includes("getElementById('terminalView')"));
    assert.doesNotMatch(pageSource, /scheduleLoginFit/);
    assert.ok(cardSource.includes("el.style.zoom = scale === 1 ? '' : String(scale)"));
    assert.ok(fitSource.includes("hasOwnProperty.call(settings, 'cardScale')"));
});

test('SFTP download asks for confirmation and uses a cancellable streamed response', () => {
    const openSource = extractFunction('sftpDownload');
    const runSource = extractFunction('runSftpDownload');
    assert.match(openSource, /sftpDownloadConfirmRequest = \{/);
    assert.match(openSource, /sftpDownloadConfirmModal/);
    assert.match(runSource, /var controller = new AbortController\(\)/);
    assert.match(runSource, /signal: controller\.signal/);
    assert.match(runSource, /response\.body && response\.body\.getReader/);
    assert.match(runSource, /download\.received \+= result\.value\.byteLength/);
});

test('SFTP folders are confirmed as temporary tar.gz archives before downloading', () => {
    const classes = new Set();
    const elements = {
        sftpDownloadConfirmTitle: { textContent: '' },
        sftpDownloadConfirmDescription: { textContent: '' },
        sftpDownloadConfirmSizeLabel: { textContent: '' },
        sftpDownloadConfirmName: { textContent: '' },
        sftpDownloadConfirmPath: { textContent: '' },
        sftpDownloadConfirmSize: { textContent: '' },
        sftpDownloadConfirmHint: { textContent: '' },
        sftpDownloadConfirmButton: { disabled: false, textContent: '' },
        sftpDownloadConfirmModal: { classList: { add: (name) => classes.add(name) } },
    };
    const session = { id: 'session-1', _connected: true };
    const sandbox = loadFunctions(
        ['normalizeRemoteFilePath', 'sftpDownloadPickerAvailable', 'updateSftpDownloadConfirmHint', 'sftpDownload'],
        {
            sftpDownloadConfirmRequest: null,
            getActiveSession: () => session,
            document: { getElementById: (id) => elements[id] || null },
            window: { isSecureContext: false },
            fmtB: (value) => String(value), parseInt,
        },
    );

    sandbox.sftpDownload('/srv/logs', 4096, true);
    assert.equal(sandbox.sftpDownloadConfirmRequest.path, '/srv/logs');
    assert.equal(sandbox.sftpDownloadConfirmRequest.name, 'logs.tar.gz');
    assert.equal(sandbox.sftpDownloadConfirmRequest.isDirectory, true);
    assert.equal(sandbox.sftpDownloadConfirmRequest.size, 0);
    assert.equal(elements.sftpDownloadConfirmTitle.textContent, '确认压缩并下载文件夹');
    assert.equal(elements.sftpDownloadConfirmSize.textContent, '压缩完成后确定');
    assert.match(elements.sftpDownloadConfirmHint.textContent, /两段/);
    assert.match(elements.sftpDownloadConfirmHint.textContent, /临时压缩包.*自动清理/);
    assert.equal(classes.has('show'), true);
});

test('SFTP file rows place rename after edit and before download/delete', () => {
    const source = extractFunction('renderSftpRow');
    const actionSource = extractFunction('handleSftpRowAction');
    const previewIndex = source.indexOf("var preview =");
    const editIndex = source.indexOf("var edit =");
    const renameIndex = source.indexOf("var rename =");
    const downloadIndex = source.indexOf("var dl =");
    const deleteIndex = source.indexOf("var del =");
    assert.ok(previewIndex >= 0 && editIndex > previewIndex && renameIndex > editIndex && downloadIndex > renameIndex && deleteIndex > downloadIndex);
    assert.match(source, /f\.Previewable/);
    assert.match(source, /data-sftp-path=/);
    assert.match(actionSource, /openRemotePreview/);
    assert.match(actionSource, /requestSftpRename/);
    assert.match(actionSource, /requestSftpDelete/);
    assert.match(actionSource, /event\.stopPropagation\(\)/);
    assert.match(source, /isDir \? '压缩并下载文件夹' : '下载'/);
    assert.match(source, /isDir \? ' directory' : ''/);
});

test('SFTP rename validates once, uses the pooled session and updates open editor paths', () => {
    const requestSource = extractFunction('confirmSftpRename');
    assert.match(indexSource, /id="sftpRenameModal"/);
    assert.match(indexSource, /id="sftpRenameInput"/);
    assert.match(requestSource, /remoteEditorRequest\('\/file\/rename'/);
    assert.match(requestSource, /sessionId:\s*session\.sftpSessionId/);
    assert.match(requestSource, /updateRemoteEditorsAfterRename\(session, oldPath, newPath, renamedDirectory\)/);
    assert.match(requestSource, /invalidateSftpDirectoryCache\(session, request\.parentPath, false\)/);

    const session = { id: 'session-1', _remoteEditorWorkspace: {} };
    const editor = {
        sessionId: session.id,
        path: '/srv/project/config/app.yaml',
        targetPath: '/srv/project/config/app.yaml',
        name: 'app.yaml',
        viewMode: 'text',
        nameInput: { value: '' },
        subtitle: { textContent: '' },
    };
    const sandbox = loadFunctions(
        ['normalizeRemoteFilePath', 'normalizeSftpDir', 'remotePathIsWithin', 'replaceRemotePathPrefix', 'remoteEditorsAffectedByRename', 'updateRemoteEditorsAfterRename'],
        {
            remoteEditors: [editor],
            remoteEditorPathLabel: (item) => item.path,
            remoteEditorApplyLanguage: () => {}, remoteEditorUpdateTab: () => {},
            setRemoteEditorRenamePending: () => {}, updateRemoteEditorWorkspaceSummary: () => {},
            renderRemoteEditorDock: () => {}, getActiveSession: () => session,
        },
    );
    const affected = sandbox.updateRemoteEditorsAfterRename(session, '/srv/project', '/srv/renamed-project', true);
    assert.equal(affected.length, 1);
    assert.equal(editor.path, '/srv/renamed-project/config/app.yaml');
    assert.equal(editor.targetPath, '/srv/renamed-project/config/app.yaml');
    assert.equal(editor.parentPath, '/srv/renamed-project/config');
    assert.equal(editor.nameInput.value, 'app.yaml');
    assert.equal(editor.subtitle.textContent, editor.path);
});

test('SFTP folder downloads show real compression progress before byte download progress', () => {
    const statusSource = extractFunction('sftpDownloadStatusLabel');
    const renderSource = extractFunction('renderSftpDownloadTransfer');
    const prepareSource = extractFunction('runSftpArchivePreparation');
    const pollSource = extractFunction('pollSftpArchivePreparation');
    const runSource = extractFunction('runSftpDownload');
    assert.match(statusSource, /download\.status === 'preparing'/);
    assert.match(renderSource, /已扫描/);
    assert.match(renderSource, /archiveProcessedBytes/);
    assert.match(renderSource, /archiveProcessedEntries/);
    assert.match(renderSource, /<i>1<\/i>压缩/);
    assert.match(renderSource, /<i>2<\/i>下载/);
    assert.match(renderSource, /download\.status === 'preparing'.*取消/);
    assert.match(prepareSource, /\/file\/archive\/prepare/);
    assert.match(prepareSource, /jobId: jobId/);
    assert.match(pollSource, /\/file\/archive\/status/);
    assert.match(pollSource, /data\.status === 'ready'/);
    assert.match(pollSource, /return runSftpDownload\(download\)/);
    assert.match(runSource, /\/file\/archive\/download/);
    assert.match(styleSource, /archive-scanning .*animation:sftpArchivePreparing/);
    assert.match(styleSource, /archive-compressing .*animation:none/);
});

test('SFTP uploads expose real browser progress and a remote-write stage', () => {
    const uploadSource = extractFunction('runSftpUpload');
    const renderSource = extractFunction('renderSftpUploadTransfer');
    const cancelSource = extractFunction('cancelSftpUploadById');
    const queueSource = extractFunction('pumpSftpUploadQueue');
    const refreshSource = extractFunction('scheduleSftpUploadRefresh');
    assert.match(uploadSource, /new XMLHttpRequest\(\)/);
    assert.match(uploadSource, /xhr\.upload\.onprogress/);
    assert.match(uploadSource, /upload\.sent = Math\.min/);
    assert.match(uploadSource, /upload\.status = 'processing'/);
    assert.match(queueSource, /SFTP_UPLOAD_CONCURRENCY/);
    assert.match(refreshSource, /clearTimeout\(session\._sftpUploadRefreshTimer\)/);
    assert.match(refreshSource, /normalizeSftpDir\(session\.sftpPath \|\| '\/'\) !== path/);
    assert.match(renderSource, /<i>1<\/i>发送/);
    assert.match(renderSource, /<i>2<\/i>远端写入/);
    assert.match(renderSource, /fmtB\(speed\) \+ '\/s · 剩余 '/);
    assert.match(cancelSource, /upload\.xhr\.abort\(\)/);
    assert.match(styleSource, /sftp-transfer-item\.upload\.processing/);
});

test('SFTP upload progress transitions through send, remote write and completion', () => {
    let lastXHR;
    let refreshed = '';
    class FakeXHR {
        constructor() {
            this.upload = {};
            this.status = 0;
            this.responseText = '';
            lastXHR = this;
        }
        open(method, url) { this.method = method; this.url = url; }
        send(body) { this.body = body; }
        abort() { if (this.onabort) this.onabort(); if (this.onloadend) this.onloadend(); }
    }
    class FakeFormData {
        constructor() { this.values = []; }
        append(name, value) { this.values.push([name, value]); }
    }
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', sftpPath: '/tmp', _sftpUploadControllers: [] };
    const upload = { id: 'upload-1', sessionId: session.id, path: '/tmp', name: 'large.bin', file: { name: 'large.bin', size: 100 }, total: 100, sent: 0, status: 'queued', xhr: null };
    const sandbox = loadFunctions(
        ['newSftpUploadId', 'runSftpUpload'],
        {
            sessions: [session],
            getSessionById: () => session,
            XMLHttpRequest: FakeXHR,
            FormData: FakeFormData,
            window: { crypto: { randomUUID: () => 'request-id' } },
            renderSftpTransfers: () => {},
            showToast: () => {},
            normalizeSftpDir: (value) => value,
            scheduleSftpUploadRefresh: (_session, value) => { refreshed = value; },
            pumpSftpUploadQueue: () => {},
            Date, Math, JSON,
        },
    );
    sandbox.runSftpUpload(upload);
    assert.equal(upload.status, 'running');
    assert.equal(lastXHR.method, 'POST');
    assert.equal(lastXHR.url, '/file/upload');
    lastXHR.upload.onprogress({ lengthComputable: true, loaded: 55, total: 110 });
    assert.equal(upload.sent, 50);
    lastXHR.upload.onload();
    assert.equal(upload.status, 'processing');
    assert.equal(upload.sent, 100);
    lastXHR.status = 200;
    lastXHR.responseText = JSON.stringify({ Msg: 'success' });
    lastXHR.onload();
    assert.equal(upload.status, 'completed');
    assert.equal(refreshed, '/tmp');
    lastXHR.onloadend();
    assert.equal(upload.xhr, null);
    assert.equal(session._sftpUploadControllers.length, 0);
});

test('SFTP upload queue respects the server per-client limit and advances after completion', () => {
    const xhrs = [];
    class FakeXHR {
        constructor() {
            this.upload = {};
            this.status = 0;
            this.responseText = '';
            xhrs.push(this);
        }
        open(method, url) { this.method = method; this.url = url; }
        send(body) { this.body = body; }
        abort() { if (this.onabort) this.onabort(); if (this.onloadend) this.onloadend(); }
    }
    class FakeFormData {
        append() {}
    }
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', sftpPath: '/tmp', _sftpUploadControllers: [], _sftpUploads: [] };
    session._sftpUploads = [1, 2, 3].map((queueOrder) => ({
        id: 'upload-' + queueOrder,
        sessionId: session.id,
        path: '/tmp',
        name: queueOrder + '.bin',
        file: { name: queueOrder + '.bin', size: 100 },
        total: 100,
        sent: 0,
        status: 'queued',
        queueOrder,
        xhr: null,
    }));
    const sandbox = loadFunctions(
        ['sftpActiveUploadCount', 'pumpSftpUploadQueue', 'runSftpUpload'],
        {
            sessions: [session],
            SFTP_UPLOAD_CONCURRENCY: 2,
            getSessionById: () => session,
            newSftpUploadId: () => 'request-id',
            XMLHttpRequest: FakeXHR,
            FormData: FakeFormData,
            renderSftpTransfers: () => {},
            showToast: () => {},
            scheduleSftpUploadRefresh: () => {},
            Date, Math, JSON,
        },
    );

    sandbox.pumpSftpUploadQueue();
    assert.equal(xhrs.length, 2);
    assert.deepEqual(session._sftpUploads.map((upload) => upload.status), ['running', 'running', 'queued']);

    xhrs[0].upload.onload();
    xhrs[0].status = 200;
    xhrs[0].responseText = JSON.stringify({ Msg: 'success' });
    xhrs[0].onload();
    xhrs[0].onloadend();

    assert.equal(xhrs.length, 3);
    assert.deepEqual(session._sftpUploads.map((upload) => upload.status), ['completed', 'running', 'running']);
});

test('late upload events cannot turn a disconnected upload into a success', () => {
    let xhr;
    class FakeXHR {
        constructor() { this.upload = {}; this.status = 0; this.responseText = ''; xhr = this; }
        open() {}
        send() {}
    }
    const upload = { id: 'upload-1', sessionId: 'session-1', path: '/tmp', name: 'file.bin', file: { size: 10 }, total: 10, sent: 0, status: 'queued', xhr: null };
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', _sftpUploadControllers: [], _sftpUploads: [upload] };
    const sandbox = loadFunctions(['runSftpUpload'], {
        sessions: [session],
        getSessionById: () => session,
        newSftpUploadId: () => 'request-id',
        XMLHttpRequest: FakeXHR,
        FormData: class FormData { append() {} },
        renderSftpTransfers: () => {},
        showToast: () => {},
        scheduleSftpUploadRefresh: () => { throw new Error('stale response refreshed the directory'); },
        pumpSftpUploadQueue: () => {},
        Date, Math, JSON,
    });

    sandbox.runSftpUpload(upload);
    upload.abortReason = 'SSH 连接已中断，上传已停止';
    upload.status = 'error';
    upload.error = upload.abortReason;
    xhr.status = 200;
    xhr.responseText = JSON.stringify({ Msg: 'success' });
    xhr.onload();
    assert.equal(upload.status, 'error');
    xhr.onabort();
    assert.equal(upload.status, 'error');
    assert.match(upload.error, /SSH 连接已中断/);
});

test('SFTP download requests preserve file and directory intent', async () => {
    let submitted;
    const session = { id: 'session-1', _connected: true, sshInfo: 'encoded-ssh-info' };
    const sandbox = loadFunctions(
        ['runSftpDownload', 'sftpNativeDownloadAvailable'],
        {
            getSessionById: () => session,
            renderSftpTransfers: () => { },
            AbortController: class AbortController { constructor() { this.signal = {}; } },
            fetch: (url, options) => {
                submitted = { url, options };
                return Promise.resolve({ ok: false, text: () => Promise.resolve('{"Msg":"expected test stop"}') });
            },
            abortSftpDownloadWriter: () => Promise.resolve(),
            requestSftpArchiveCancel: () => Promise.resolve(),
            requestWasAborted: () => false,
            showToast: () => { },
        },
    );
    const archiveJobId = '01234567-89ab-cdef-0123-456789abcdef';
    const download = { sessionId: session.id, path: '/srv/logs', name: 'logs.tar.gz', isDirectory: true, archiveReady: true, archiveJobId, status: 'queued' };

    await sandbox.runSftpDownload(download);

    assert.equal(submitted.url, '/file/archive/download');
    assert.deepEqual(JSON.parse(submitted.options.body), {
        jobId: archiveJobId,
    });
    assert.equal(download.status, 'error');

    const fileDownload = { sessionId: session.id, path: '/srv/readme.txt', name: 'readme.txt', isDirectory: false, status: 'queued' };
    await sandbox.runSftpDownload(fileDownload);
    assert.deepEqual(JSON.parse(submitted.options.body), {
        sshInfo: session.sshInfo,
        path: fileDownload.path,
        archive: false,
    });
    assert.equal(fileDownload.status, 'error');
});

test('SFTP folder preparation uses a client job id and transitions through the status endpoint', async () => {
    const jobId = '01234567-89ab-cdef-0123-456789abcdef';
    const session = { id: 'session-1', _connected: true, sshInfo: 'encoded-ssh-info' };
    let prepareRequest;
    let pollArguments;
    const sandbox = loadFunctions(
        ['clearSftpArchivePoll', 'newSftpArchiveJobId', 'runSftpArchivePreparation'],
        {
            getSessionById: () => session,
            renderSftpTransfers: () => { },
            crypto: { randomUUID: () => jobId },
            AbortController: class AbortController { constructor() { this.signal = {}; } },
            remoteEditorRequest: (url, body) => {
                prepareRequest = { url, body };
                return Promise.resolve({ jobId });
            },
            pollSftpArchivePreparation: (...args) => { pollArguments = args; return Promise.resolve(true); },
            requestSftpArchiveCancel: () => Promise.resolve(),
            requestWasAborted: () => false,
            showToast: () => { },
            clearTimeout: () => { },
            Math, Promise,
        },
    );
    const download = { sessionId: session.id, path: '/srv/logs', name: 'logs.tar.gz', archiveAttempt: 0 };

    assert.equal(await sandbox.runSftpArchivePreparation(download), true);
    assert.equal(prepareRequest.url, '/file/archive/prepare');
    assert.deepEqual(JSON.parse(JSON.stringify(prepareRequest.body)), { sshInfo: session.sshInfo, path: download.path, jobId });
    assert.equal(download.archiveAttempt, 1);
    assert.equal(download.archiveJobId, jobId);
    assert.equal(pollArguments[0], download);
    assert.equal(pollArguments[1], session);
    assert.equal(pollArguments[2], 1);
    assert.equal(pollArguments[3], jobId);
});

test('SFTP folder status switches from compression to the prepared archive download', async () => {
    const jobId = '01234567-89ab-cdef-0123-456789abcdef';
    const session = { id: 'session-1' };
    let downloads = 0;
    const sandbox = loadFunctions(
        ['applySftpArchiveStatus', 'pollSftpArchivePreparation'],
        {
            AbortController: class AbortController { constructor() { this.signal = {}; } },
            remoteEditorRequest: (url, body) => {
                assert.equal(url, '/file/archive/status');
                assert.deepEqual(JSON.parse(JSON.stringify(body)), { jobId });
                return Promise.resolve({ status: 'ready', percent: 100, totalBytes: 1000, processedBytes: 1000, totalEntries: 8, processedEntries: 8, archiveSize: 420 });
            },
            runSftpDownload: () => { downloads++; return Promise.resolve(true); },
            renderSftpTransfers: () => { },
            requestSftpArchiveCancel: () => Promise.resolve(),
            requestWasAborted: () => false,
            showToast: () => { },
            parseInt, Math, Promise,
        },
    );
    const download = { status: 'preparing', archiveAttempt: 3, archiveJobId: jobId };

    assert.equal(await sandbox.pollSftpArchivePreparation(download, session, 3, jobId), true);
    assert.equal(download.archiveReady, true);
    assert.equal(download.archivePercent, 100);
    assert.equal(download.expectedSize, 420);
    assert.equal(download.total, 420);
    assert.equal(downloads, 1);
});

test('cancelling folder preparation wakes polling and cancels the server task', () => {
    const jobId = '01234567-89ab-cdef-0123-456789abcdef';
    let clearedTimer = 0;
    let pollWoke = 0;
    let aborted = 0;
    let cancelRequest;
    const sandbox = loadFunctions(
        ['clearSftpArchivePoll', 'requestSftpArchiveCancel', 'cancelSftpDownload'],
        {
            fetch: (url, options) => { cancelRequest = { url, options }; return Promise.resolve({ ok: true }); },
            clearTimeout: () => { clearedTimer++; },
            abortSftpDownloadWriter: () => Promise.resolve(),
            renderSftpTransfers: () => { },
            getSessionById: () => ({}),
            Promise,
        },
    );
    const download = {
        sessionId: 'session-1', status: 'preparing', archiveAttempt: 1, archiveJobId: jobId,
        pollTimer: 9, pollResolve: () => { pollWoke++; }, controller: { abort: () => { aborted++; } },
    };

    sandbox.cancelSftpDownload(download);

    assert.equal(download.status, 'cancelled');
    assert.equal(download.archiveAttempt, 2);
    assert.equal(download.pollTimer, null);
    assert.equal(download.pollResolve, null);
    assert.equal(clearedTimer, 1);
    assert.equal(pollWoke, 1);
    assert.equal(aborted, 1);
    assert.equal(cancelRequest.url, '/file/archive/cancel');
    assert.deepEqual(JSON.parse(cancelRequest.options.body), { jobId });
    assert.equal(cancelRequest.options.keepalive, true);
});

test('stale folder archive polling cannot repaint a newer retry', async () => {
    let statusRequests = 0;
    const sandbox = loadFunctions(
        ['applySftpArchiveStatus', 'pollSftpArchivePreparation'],
        {
            remoteEditorRequest: () => { statusRequests++; return Promise.resolve({}); },
            Promise,
        },
    );
    const download = { status: 'preparing', archiveAttempt: 4, archiveJobId: 'new-job' };
    assert.equal(await sandbox.pollSftpArchivePreparation(download, {}, 3, 'old-job'), false);
    assert.equal(statusRequests, 0);
});

test('SFTP deletion requires confirmation, submits once and refreshes the original directory', async () => {
    const request = deferred();
    const modalClasses = new Set();
    const elements = {
        sftpDeleteConfirmModal: { classList: { add: (name) => modalClasses.add(name), remove: (name) => modalClasses.delete(name), contains: (name) => modalClasses.has(name) } },
        sftpDeleteConfirmName: { textContent: '' },
        sftpDeleteConfirmPath: { textContent: '' },
        sftpDeleteConfirmStatus: { textContent: '', className: '' },
        sftpDeleteConfirmButton: { disabled: false, textContent: '', focus: () => {} },
        sftpDeleteCancelButton: { disabled: false },
        sftpDeleteCloseButton: { disabled: false },
    };
    const session = { id: 'session-1', sshInfo: 'ssh', sftpPath: '/tmp', _connected: true, _sftpDeleteController: null };
    let deleteCalls = 0;
    let refreshedPath = '';
    let refreshedSession = null;
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorFor', 'remoteEditorIsDirty', 'setSftpDeleteConfirmBusy', 'setRemoteEditorDeletePending', 'requestSftpDelete', 'hideSftpDeleteConfirm', 'confirmSftpDelete'],
        {
            sessions: [session], remoteEditors: [], sftpDeleteConfirmRequest: null,
            document: { getElementById: (id) => elements[id] || null },
            getActiveSession: () => session, getSessionById: (id) => id === session.id ? session : null,
            showToast: () => {}, restoreRemoteEditor: () => {}, remoteEditorSetStatus: () => {},
            abortSessionController: () => {}, requestWasAborted: (err) => err && err.name === 'AbortError',
            remoteEditorRequest: (url, body) => {
                deleteCalls++;
                assert.equal(url, '/file/delete');
                assert.deepEqual(JSON.parse(JSON.stringify(body)), { sshInfo: 'ssh', path: '/tmp/delete.txt' });
                return request.promise;
            },
            destroyRemoteEditor: () => {},
            invalidateSftpDirectoryCache: () => {},
            sftpLoad: (path, target) => { refreshedPath = path; refreshedSession = target; },
            setTimeout: (fn) => fn(), AbortController, Promise,
        },
    );

    sandbox.requestSftpDelete('/tmp/delete.txt');
    assert.equal(deleteCalls, 0);
    assert.equal(modalClasses.has('show'), true);
    assert.equal(elements.sftpDeleteConfirmPath.textContent, '/tmp/delete.txt');

    const deleting = sandbox.confirmSftpDelete();
    assert.equal(deleteCalls, 1);
    assert.equal(await sandbox.confirmSftpDelete(), false);
    assert.equal(deleteCalls, 1);
    request.resolve({});
    assert.equal(await deleting, true);
    assert.equal(refreshedPath, '/tmp');
    assert.equal(refreshedSession, session);
    assert.equal(modalClasses.has('show'), false);
});

test('cancelling SFTP delete confirmation sends no request and dirty editors are protected', () => {
    const modalClasses = new Set();
    const elements = {
        sftpDeleteConfirmModal: { classList: { add: (name) => modalClasses.add(name), remove: (name) => modalClasses.delete(name) } },
        sftpDeleteConfirmName: { textContent: '' },
        sftpDeleteConfirmPath: { textContent: '' },
        sftpDeleteConfirmStatus: { textContent: '', className: '' },
        sftpDeleteConfirmButton: { disabled: false, textContent: '', focus: () => {} },
        sftpDeleteCancelButton: { disabled: false },
        sftpDeleteCloseButton: { disabled: false },
    };
    const session = { id: 'session-1', _connected: true };
    const editor = { sessionId: session.id, path: '/tmp/dirty.txt', loaded: true, originalContent: 'old', textarea: { value: 'new' } };
    let restored = 0;
    let requests = 0;
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorFor', 'remoteEditorIsDirty', 'setSftpDeleteConfirmBusy', 'requestSftpDelete', 'hideSftpDeleteConfirm'],
        {
            remoteEditors: [], sftpDeleteConfirmRequest: null,
            document: { getElementById: (id) => elements[id] || null },
            getActiveSession: () => session, showToast: () => {}, restoreRemoteEditor: () => { restored++; },
            remoteEditorRequest: () => { requests++; },
            setTimeout: (fn) => fn(),
        },
    );

    sandbox.requestSftpDelete('/tmp/clean.txt');
    sandbox.hideSftpDeleteConfirm();
    assert.equal(requests, 0);
    assert.equal(modalClasses.has('show'), false);

    sandbox.remoteEditors.push(editor);
    sandbox.requestSftpDelete('/tmp/dirty.txt');
    assert.equal(restored, 1);
    assert.equal(sandbox.sftpDeleteConfirmRequest, null);
});

test('SFTP delete refresh is skipped after navigating away from the original directory', () => {
    const source = extractFunction('confirmSftpDelete');
    assert.match(source, /normalizeSftpDir\(session\.sftpPath \|\| '\/'\) === request\.parentPath/);
});

test('SFTP transfer controls support pause, resume and cancellation', () => {
    const pauseSource = extractFunction('pauseSftpDownload');
    const resumeSource = extractFunction('resumeSftpDownload');
    const cancelSource = extractFunction('cancelSftpDownload');
    assert.match(pauseSource, /download\.status = 'paused'/);
    assert.match(resumeSource, /download\.status = 'running'/);
    assert.match(cancelSource, /download\.controller\.abort\(\)/);
});

test('terminal disconnect does not cancel an independent SFTP download', () => {
    const closeHandler = extractFunction('connectSession');
    const cancelSource = extractFunction('cancelSessionSftpRequests');
    assert.match(closeHandler, /cancelSessionSftpRequests\(session, false, true\)/);
    assert.match(cancelSource, /if \(cancelDownloads\) \{/);
});

test('a minimized remote editor refreshes its dock dirty state after save', () => {
    const source = extractFunction('remoteEditorUpdateMetrics');
    assert.match(source, /workspace && workspace\.minimized/);
    assert.match(source, /renderRemoteEditorDock\(getActiveSession\(\)\)/);
});

test('saving a remote editor refreshes metadata in the normalized visible SFTP directory', async () => {
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', sftpPath: '', _remoteEditorControllers: [] };
    const editor = {
        sessionId: session.id, parentPath: '/', path: '/test.txt', name: 'test.txt', version: 'v1',
        targetPath: '/test.txt', originalContent: 'old', saving: false,
        subtitle: { textContent: '' }, textarea: { value: 'new' },
    };
    let refreshedPath = '';
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorPathLabel', 'remoteEditorSession', 'remoteEditorIsDirty', 'remoteEditorSetStatus', 'removeRemoteEditorController', 'saveRemoteEditor'],
        {
            sessions: [session], remoteEditors: [editor],
            getSessionById: (id) => id === session.id ? session : null,
            remoteEditorRequest: () => Promise.resolve({ version: 'v2' }),
            remoteEditorUpdateMetrics: () => {}, showToast: () => {}, requestWasAborted: () => false,
            invalidateSftpDirectoryCache: () => {},
            sftpLoad: (path, target) => { refreshedPath = path; assert.equal(target, session); },
            AbortController, Promise,
        },
    );

    assert.equal(await sandbox.saveRemoteEditor(editor, false), true);
    assert.equal(refreshedPath, '/');
});

test('remote editor identity is scoped to the SSH session and normalized path', () => {
    const first = { id: 'first' };
    const second = { id: 'second' };
    const sandbox = loadFunctions(
        ['normalizeRemoteFilePath', 'remoteEditorFor'],
        {
            remoteEditors: [
                { sessionId: 'first', path: '/etc/app.conf' },
                { sessionId: 'second', path: '/etc/app.conf' },
            ],
        },
    );

    assert.equal(sandbox.normalizeRemoteFilePath('etc//app.conf/'), '/etc/app.conf');
    assert.equal(sandbox.remoteEditorFor(first, '//etc//app.conf/').sessionId, 'first');
    assert.equal(sandbox.remoteEditorFor(second, '/etc/app.conf').sessionId, 'second');
});

test('remote paths preserve literal backslashes and distinguish them from directories', () => {
    const session = { id: 'first' };
    const literal = { sessionId: session.id, path: '/tmp/a\\b.txt' };
    const nested = { sessionId: session.id, path: '/tmp/a/b.txt' };
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorFor', 'remotePathIsWithin', 'replaceRemotePathPrefix'],
        { remoteEditors: [literal, nested] },
    );
    for (const value of ['/tmp/a\\b.txt', '/tmp/dir\\name/file.txt', '/tmp/ file ', '/tmp/目录\\文件']) {
        assert.equal(sandbox.normalizeRemoteFilePath(value), value);
        assert.equal(sandbox.normalizeSftpDir(value), value);
    }
    assert.equal(sandbox.remoteEditorFor(session, literal.path), literal);
    assert.equal(sandbox.remoteEditorFor(session, nested.path), nested);
    assert.equal(sandbox.remotePathIsWithin(literal.path, '/tmp/a'), false);
    assert.equal(sandbox.replaceRemotePathPrefix('/tmp/a\\b/file.txt', '/tmp/a\\b', '/tmp/c'), '/tmp/c/file.txt');
    assert.equal(sandbox.replaceRemotePathPrefix(nested.path, '/tmp/a\\b', '/tmp/c'), nested.path);
});

test('text and media views of the same remote path use separate document identities', () => {
    const first = { id: 'session-1' };
    const sandbox = loadFunctions(
        ['normalizeRemoteFilePath', 'remoteEditorFor'],
        {
            remoteEditors: [
                { sessionId: first.id, path: '/srv/logo.svg', viewMode: 'text' },
                { sessionId: first.id, path: '/srv/logo.svg', viewMode: 'image' },
            ],
        },
    );

    assert.equal(sandbox.remoteEditorFor(first, '/srv/logo.svg', 'text').viewMode, 'text');
    assert.equal(sandbox.remoteEditorFor(first, '/srv/logo.svg', 'image').viewMode, 'image');
});

test('remote workbench uses wrapped tabs instead of overlapping one window per file', () => {
    const createSource = extractFunction('createRemoteEditorElement');
    const workspaceSource = extractFunction('createRemoteEditorWorkspace');
    assert.match(createSource, /createRemoteEditorWorkspace\(session\)/);
    assert.match(createSource, /remote-editor-tab/);
    assert.match(createSource, /workspace\.tabs\.appendChild\(tab\)/);
    assert.match(workspaceSource, /remote-editor-panes/);
    assert.match(styleSource, /\.remote-editor-tabs\{[^}]*flex-wrap:wrap/);
    assert.match(styleSource, /\.remote-editor-document\.is-active\{display:flex\}/);
    assert.match(styleSource, /html\[data-theme="dark"\] \.remote-editor-code-surface \.remote-editor-textarea\{background:transparent!important/);
});

test('remote text workbench detects common languages and escapes highlighted source', () => {
    const sandbox = loadFunctions(
        ['remoteEditorLanguageForName', 'remoteEditorEscapeCode', 'remoteEditorHighlightWithRules', 'remoteEditorHighlightMarkupTag', 'remoteEditorHighlightMarkup', 'remoteEditorHighlightCode'],
        {},
    );
    assert.equal(sandbox.remoteEditorLanguageForName('app.py').label, 'Python');
    assert.equal(sandbox.remoteEditorLanguageForName('Dockerfile').id, 'docker');
    const html = sandbox.remoteEditorHighlightCode('<script>const answer = 42;</script>', 'html');
    assert.match(html, /tok-tag/);
    assert.doesNotMatch(html, /<script>/);
    const python = sandbox.remoteEditorHighlightCode('def hello():\n    return \"world\"', 'python');
    assert.match(python, /tok-keyword/);
    assert.match(python, /tok-string/);
});

test('remote text workbench includes a lightweight synchronized minimap', () => {
    const createSource = extractFunction('createRemoteEditorElement');
    const drawSource = extractFunction('drawRemoteEditorMinimap');
    const geometrySource = extractFunction('remoteEditorMinimapGeometry');
    const viewportSource = extractFunction('syncRemoteEditorMinimapViewport');
    const scrollSource = extractFunction('scrollRemoteEditorFromMinimap');
    const setupSource = extractFunction('setupRemoteEditorMinimap');
    const destroySource = extractFunction('destroyRemoteEditor');
    assert.match(createSource, /remote-editor-minimap-wrap/);
    assert.match(createSource, /remote-editor-minimap/);
    assert.match(createSource, /remote-editor-minimap-viewport/);
    assert.match(viewportSource, /textarea\.scrollTop/);
    assert.match(drawSource, /_minimapMapHeight/);
    assert.match(drawSource, /rowIndex \* rowHeight/);
    assert.match(geometrySource, /mapHeight/);
    assert.match(viewportSource, /classList\.toggle\('is-scrollable'/);
    assert.match(viewportSource, /aria-valuenow/);
    assert.match(scrollSource, /textarea\.scrollTop =/);
    assert.match(setupSource, /setPointerCapture/);
    assert.match(setupSource, /releasePointerCapture/);
    assert.match(setupSource, /event\.key === 'PageDown'/);
    assert.match(createSource, /minimapResizeObserver = new ResizeObserver/);
    assert.match(destroySource, /minimapResizeObserver\.disconnect\(\)/);
    assert.match(styleSource, /\.remote-editor-minimap-wrap\{/);
    assert.match(styleSource, /\.remote-editor-minimap-viewport\{/);
});

test('remote minimap drag maps its visible handle to the editor scroll range', () => {
    const textarea = { scrollHeight: 1000, clientHeight: 200, scrollTop: 0 };
    const sandbox = loadFunctions(
        ['remoteEditorMinimapGeometry', 'syncRemoteEditorMinimapViewport', 'scrollRemoteEditorFromMinimap'],
        {
            syncRemoteEditorCodeScroll: () => {},
            isFinite,
            Number,
            Math,
        },
    );
    const editor = {
        textarea,
        _minimapMapHeight: 100,
        minimapWrap: {
            getBoundingClientRect: () => ({ top: 100, height: 200 }),
            classList: { toggle() {} },
            setAttribute() {},
        },
        minimapViewport: { style: {} },
    };
    sandbox.scrollRemoteEditorFromMinimap(editor, 152, 10);
    assert.ok(textarea.scrollTop > 390 && textarea.scrollTop < 410);
});

test('remote minimap handle stays inside the height occupied by short-file content', () => {
    const attributes = {};
    const textarea = { clientHeight: 200, scrollHeight: 1000, scrollTop: 800 };
    const sandbox = loadFunctions(
        ['remoteEditorMinimapGeometry', 'syncRemoteEditorMinimapViewport'],
        { isFinite, Number, Math },
    );
    const editor = {
        textarea,
        _minimapMapHeight: 100,
        minimapWrap: {
            getBoundingClientRect: () => ({ width: 50, height: 200 }),
            classList: { toggle() {} },
            setAttribute: (name, value) => { attributes[name] = value; },
        },
        minimapViewport: { style: {} },
    };

    sandbox.syncRemoteEditorMinimapViewport(editor);

    const top = parseFloat(editor.minimapViewport.style.top);
    const height = parseFloat(editor.minimapViewport.style.height);
    assert.equal(attributes['aria-valuenow'], '100');
    assert.ok(top > 2);
    assert.ok(Math.abs(top + height - 102) < 0.001);
});

test('remote minimap records the actual drawn height for a short scrollable file', () => {
    const lines = Array.from({ length: 20 }, (_, index) => 'line ' + index).join('\n');
    const context = {
        setTransform() {}, clearRect() {}, fillRect() {},
        set globalAlpha(value) { this._globalAlpha = value; },
        set fillStyle(value) { this._fillStyle = value; },
    };
    const sandbox = loadFunctions(
        ['remoteEditorMinimapGeometry', 'syncRemoteEditorMinimapViewport', 'drawRemoteEditorMinimap'],
        { window: { devicePixelRatio: 1 }, isFinite, Number, Math },
    );
    const editor = {
        textarea: { value: lines, clientHeight: 100, scrollHeight: 400, scrollTop: 0 },
        el: { classList: { contains: (name) => name === 'is-active' } },
        minimap: { width: 0, height: 0, getContext: () => context },
        minimapWrap: {
            getBoundingClientRect: () => ({ width: 50, height: 200 }),
            classList: { toggle() {} },
            setAttribute() {},
        },
        minimapViewport: { style: {} },
        language: { id: 'text' },
    };

    sandbox.drawRemoteEditorMinimap(editor, true);

    assert.ok(editor._minimapMapHeight > 20);
    assert.ok(editor._minimapMapHeight < 196);
});

test('remote minimap scrolling reuses its cached drawing for large files', () => {
    const attributes = {};
    const textarea = {
        clientHeight: 200,
        scrollHeight: 1000,
        scrollTop: 400,
        get value() { throw new Error('scrolling reparsed the complete file'); },
    };
    const sandbox = loadFunctions(['remoteEditorMinimapGeometry', 'syncRemoteEditorMinimapViewport', 'drawRemoteEditorMinimap'], {
        window: { devicePixelRatio: 1 },
        isFinite,
        Number,
        Math,
    });
    const editor = {
        textarea,
        _minimapDrawn: true,
        _minimapMapHeight: 196,
        el: { classList: { contains: (name) => name === 'is-active' } },
        minimap: { width: 50, height: 200 },
        minimapWrap: {
            getBoundingClientRect: () => ({ width: 50, height: 200 }),
            classList: { toggle() {} },
            setAttribute: (name, value) => { attributes[name] = value; },
        },
        minimapViewport: { style: {} },
    };

    sandbox.drawRemoteEditorMinimap(editor, false);

    assert.equal(attributes['aria-valuenow'], '50');
    assert.ok(parseFloat(editor.minimapViewport.style.top) > 2);
});

test('large remote files switch to a native low-overhead editing mode', () => {
    const metricsSource = extractFunction('remoteEditorUpdateMetrics');
    const inputSource = extractFunction('remoteEditorHandleLargeFileInput');
    const decorationSource = extractFunction('scheduleRemoteEditorDecorations');
    const createSource = extractFunction('createRemoteEditorElement');
    assert.match(metricsSource, /lines > remoteEditorLargeFileMaxLines/);
    assert.match(metricsSource, /classList\.toggle\('is-large-file'/);
    assert.match(inputSource, /editor\._metricsTimer = setTimeout/);
    assert.match(inputSource, /editor\.highlightCode\.textContent = ''/);
    assert.match(decorationSource, /if \(largeFileMode\)[\s\S]*classList\.add\('highlight-disabled'\)[\s\S]*return;/);
    assert.match(createSource, /syncRemoteEditorMinimapViewport\(editor\)/);
    assert.match(styleSource, /\.remote-editor-document\.is-large-file \.remote-editor-gutter/);
    assert.match(styleSource, /\.remote-editor-document\.is-large-file \.remote-editor-minimap-wrap/);
    assert.match(styleSource, /\.remote-editor-document\.highlight-disabled \.remote-editor-highlight\{display:none\}/);
});

test('remote editor selection stays aligned through the final lines', () => {
    const textarea = { scrollTop: 321, scrollLeft: 47 };
    textarea.scrollWidth = 1200;
    textarea.clientWidth = 800;
    const toggles = [];
    const editor = { textarea, el: { classList: { toggle: (name, enabled) => toggles.push([name, enabled]) } }, gutter: { scrollTop: 0 }, highlight: { scrollTop: 0, scrollLeft: 0 } };
    const sandbox = loadFunctions(['syncRemoteEditorCodeScroll'], {});
    sandbox.syncRemoteEditorCodeScroll(editor);
    assert.equal(editor.gutter.scrollTop, 321);
    assert.equal(editor.highlight.scrollTop, 321);
    assert.equal(editor.highlight.scrollLeft, 47);
    assert.deepEqual(toggles, [['has-horizontal-scroll', true]]);

    assert.match(styleSource, /\.remote-editor-code-body\{--remote-editor-pad-top:13px;--remote-editor-pad-inline:16px;--remote-editor-pad-bottom:42px/);
    assert.match(styleSource, /\.remote-editor-highlight,\.remote-editor-textarea\{[^}]*padding:var\(--remote-editor-pad-top\) var\(--remote-editor-pad-inline\) var\(--remote-editor-pad-bottom\)/);
    assert.match(styleSource, /\.remote-editor-highlight\{[^}]*scrollbar-width:thin/);
    assert.match(styleSource, /\.remote-editor-highlight\{[^}]*padding-right:0/);
    assert.match(styleSource, /\.remote-editor-highlight::-webkit-scrollbar\{width:10px;height:10px\}/);
    assert.match(styleSource, /\.remote-editor-document\.has-horizontal-scroll \.remote-editor-gutter\{border-bottom:10px solid #06080a\}/);
    const decorationSource = extractFunction('scheduleRemoteEditorDecorations');
    assert.match(decorationSource, /if \(value\.slice\(-1\) === '\\n'\) highlighted \+= '\\n'/);
    assert.doesNotMatch(decorationSource, /remoteEditorHighlightCode\([^;]+\)\s*\+\s*['"]\\n/);
});

test('image, icon and video previews use authenticated cancellable range streaming', () => {
    const kindSource = extractFunction('remotePreviewKindForName');
    const openSource = extractFunction('openRemotePreview');
    const loadSource = extractFunction('loadRemotePreview');
    const revokeSource = extractFunction('revokeRemotePreviewToken');
    const destroySource = extractFunction('destroyRemoteEditor');
    assert.match(kindSource, /\.ico/);
    assert.match(kindSource, /\.mp4/);
    assert.match(openSource, /remoteEditorFor\(session, path, kind\)/);
    assert.match(loadSource, /remoteEditorRequest\('\/file\/preview\/authorize'/);
    assert.match(loadSource, /controller\.signal/);
    assert.match(loadSource, /document\.createElement\('video'\)/);
    assert.match(loadSource, /document\.createElement\('img'\)/);
    assert.match(loadSource, /media\.src = editor\.previewUrl/);
    assert.match(revokeSource, /fetch\('\/file\/preview\/revoke'/);
    assert.match(revokeSource, /keepalive: true/);
    assert.match(destroySource, /releaseRemotePreviewAuthorization\(editor\)/);
});

test('closing an SSH tab is deferred while one of its editors is dirty', () => {
    const session = { id: 'session-1' };
    const clean = { sessionId: 'session-1', originalContent: 'same', textarea: { value: 'same' } };
    const dirty = { sessionId: 'session-1', originalContent: 'old', textarea: { value: 'new' } };
    let prompted;
    const sandbox = loadFunctions(
        ['remoteEditorIsDirty', 'requestCloseRemoteEditorsForSession'],
        {
            remoteEditors: [clean, dirty, { sessionId: 'other', originalContent: 'x', textarea: { value: 'y' } }],
            showRemoteEditorClosePrompt: (queue, onComplete) => { prompted = { queue, onComplete }; },
        },
    );
    const afterClose = () => {};

    assert.equal(sandbox.requestCloseRemoteEditorsForSession(session, afterClose), true);
    assert.deepEqual(Array.from(prompted.queue), [dirty]);
    assert.equal(prompted.onComplete, afterClose);
});

test('deferred SSH tab close resolves the original session after tab order changes', () => {
    const source = extractFunction('closeTab');
    assert.match(source, /var requestedSession = sessions\[idx\];/);
    assert.match(source, /var currentIndex = sessions\.indexOf\(requestedSession\);/);
    assert.doesNotMatch(source, /function \(\) \{ closeTab\(idx, true\); \}/);
});

test('saving an editor keeps modifications typed while the request is in flight', async () => {
    const request = deferred();
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', _remoteEditorControllers: [] };
    const editor = {
        sessionId: session.id,
        path: '/tmp/test.txt', targetPath: '/tmp/test.txt', version: 'v1', originalContent: 'old', saving: false,
        subtitle: { textContent: '' },
        textarea: { value: 'sent content' },
    };
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorPathLabel', 'remoteEditorSession', 'remoteEditorIsDirty', 'remoteEditorSetStatus', 'removeRemoteEditorController', 'saveRemoteEditor'],
        {
            sessions: [session], remoteEditors: [editor],
            getSessionById: (id) => id === session.id ? session : null,
            remoteEditorRequest: () => request.promise,
            remoteEditorUpdateMetrics: () => {}, showToast: () => {},
            requestWasAborted: () => false, AbortController, Promise,
        },
    );

    const saving = sandbox.saveRemoteEditor(editor, false);
    editor.textarea.value = 'newer content typed during save';
    request.resolve({ version: 'v2' });
    assert.equal(await saving, true);
    assert.equal(editor.originalContent, 'sent content');
    assert.equal(editor.version, 'v2');
    assert.equal(sandbox.remoteEditorIsDirty(editor), true);
});

test('remote editor save endpoint carries the opened version fingerprint', () => {
    const source = extractFunction('saveRemoteEditor');
    assert.match(source, /var sentVersion = editor\.version;/);
    assert.match(source, /version: sentVersion/);
    assert.match(source, /var sentTargetPath = creating \? '' : normalizeRemoteFilePath\(editor\.targetPath \|\| sentPath\);/);
    assert.match(source, /targetPath: sentTargetPath/);
    assert.match(source, /var creating = !!editor\.isNew;/);
    assert.match(source, /create: creating/);
});

test('remote editor keeps the resolved symbolic link target returned while opening', () => {
    const loadSource = extractFunction('loadRemoteEditor');
    assert.match(loadSource, /editor\.targetPath = normalizeRemoteFilePath\(data\.targetPath \|\| editor\.path\);/);
    assert.match(loadSource, /已加载符号链接目标/);

    const sandbox = loadFunctions(
        ['normalizeRemoteFilePath', 'remoteEditorPathLabel'],
        {},
    );
    assert.equal(
        sandbox.remoteEditorPathLabel({ path: '/etc/nginx/dujiao-next.conf', targetPath: '/etc/nginx/sites-available/dujiao-next.conf' }),
        '/etc/nginx/dujiao-next.conf → /etc/nginx/sites-available/dujiao-next.conf',
    );
});

test('remote editor saves a symbolic link through its resolved target without replacing the link path', async () => {
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', sftpPath: '/etc/nginx', _remoteEditorControllers: [] };
    const editor = {
        sessionId: session.id, parentPath: '/etc/nginx', path: '/etc/nginx/dujiao-next.conf',
        targetPath: '/etc/nginx/sites-available/dujiao-next.conf', name: 'dujiao-next.conf', version: 'link-v1',
        originalContent: 'old', saving: false, subtitle: { textContent: '' }, textarea: { value: 'new' },
    };
    let sentBody;
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorPathLabel', 'remoteEditorSession', 'remoteEditorIsDirty', 'remoteEditorSetStatus', 'removeRemoteEditorController', 'saveRemoteEditor'],
        {
            sessions: [session], remoteEditors: [editor],
            getSessionById: (id) => id === session.id ? session : null,
            remoteEditorRequest: (url, body) => {
                assert.equal(url, '/file/edit/save');
                sentBody = body;
                return Promise.resolve({ version: 'link-v2', targetPath: '/etc/nginx/sites-available/dujiao-next.conf' });
            },
            remoteEditorUpdateMetrics: () => {}, showToast: () => {}, requestWasAborted: () => false,
            invalidateSftpDirectoryCache: () => {}, sftpLoad: () => {}, AbortController, Promise,
        },
    );

    assert.equal(await sandbox.saveRemoteEditor(editor, false), true);
    assert.equal(sentBody.path, '/etc/nginx/dujiao-next.conf');
    assert.equal(sentBody.targetPath, '/etc/nginx/sites-available/dujiao-next.conf');
    assert.equal(sentBody.version, 'link-v1');
    assert.equal(editor.subtitle.textContent, '/etc/nginx/dujiao-next.conf → /etc/nginx/sites-available/dujiao-next.conf');
});

test('new remote files are created in the active SFTP directory without overwriting', () => {
    const openSource = extractFunction('openNewRemoteFile');
    const saveSource = extractFunction('saveRemoteEditor');
    assert.match(openSource, /normalizeSftpDir\(session\.sftpPath/);
    assert.match(openSource, /isNew: true/);
    assert.match(saveSource, /sanitizeRemoteFileName/);
    assert.match(saveSource, /var creating = !!editor\.isNew;/);
    assert.match(saveSource, /create: creating/);
    assert.match(saveSource, /editor\.isNew = false/);
});

test('recommended scripts persist usage and sort recently used entries first', () => {
    const sortSource = extractFunction('sortedPresetScripts');
    const runSource = extractFunction('runPresetScript');
    assert.match(sortSource, /b\.lastUsed !== a\.lastUsed/);
    assert.match(sortSource, /b\.useCount !== a\.useCount/);
    assert.match(runSource, /recordPresetUsage\(preset\)/);
});

test('version labels use the embedded build version instead of a stale hard-coded release', () => {
    const source = extractFunction('setVersionLabels');
    assert.match(source, /window\.__WEBSSH_APP_VERSION__/);
    assert.doesNotMatch(source, /0\.5\.43/);
    assert.match(appSource, /loadVersionCache/);
});

test('a cached remote version cannot stay below the running release after an update', () => {
    const labels = {
        currentVersionLabel: { textContent: '' },
        remoteVersionLabel: { textContent: '' },
    };
    const sandbox = loadFunctions(
        ['compareAppVersions', 'setVersionLabels'],
        {
            window: { __WEBSSH_APP_VERSION__: '0.5.60' },
            document: { getElementById: (id) => labels[id] || null },
            parseInt, Math,
        },
    );

    sandbox.setVersionLabels({ currentVersion: '0.5.60', latestVersion: '0.5.43' });
    assert.equal(labels.currentVersionLabel.textContent, '0.5.60');
    assert.equal(labels.remoteVersionLabel.textContent, '0.5.60');
    assert.equal(sandbox.compareAppVersions('0.5.60', '0.5.9'), 1);
    assert.equal(sandbox.compareAppVersions('0.5.60', '0.5.60'), 0);
});

test('runtime config keeps a newer cached remote release while refreshing current version', () => {
    const labels = {
        currentVersionLabel: { textContent: '' },
        remoteVersionLabel: { textContent: '' },
    };
    const sandbox = loadFunctions(
        ['compareAppVersions', 'setVersionLabels', 'applyRunningAppVersion'],
        {
            VERSION_CACHE_KEY: 'version-cache',
            window: { __WEBSSH_APP_VERSION__: '0.5.59' },
            document: { getElementById: (id) => labels[id] || null },
            safeStorageGet: () => JSON.stringify({ latestVersion: '0.5.61' }),
            JSON, parseInt, Math,
        },
    );

    sandbox.applyRunningAppVersion('0.5.60');
    assert.equal(sandbox.window.__WEBSSH_APP_VERSION__, '0.5.60');
    assert.equal(labels.currentVersionLabel.textContent, '0.5.60');
    assert.equal(labels.remoteVersionLabel.textContent, '0.5.61');
});

test('version update tracking survives slow builds and service restarts', () => {
    const pollSource = extractFunction('pollVersionUpdateStatus');
    const runSource = extractFunction('runVersionUpdate');
    const accountSource = extractFunction('applyCurrentAccount');
    assert.match(appSource, /ACTIVE_VERSION_UPDATE_KEY = 'webssh_active_version_update'/);
    assert.match(pollSource, /saveActiveVersionUpdate\(task\)/);
    assert.match(pollSource, /setTimeout\(tick, delay\)/);
    assert.match(pollSource, /90 \* 60 \* 1000/);
    assert.doesNotMatch(pollSource, /240000|300000|setInterval/);
    assert.match(runSource, /if \(!updater\)/);
    assert.match(runSource, /pollVersionUpdateStatus\('', task/);
    assert.match(accountSource, /resumeVersionUpdateIfNeeded\(\)/);
});

test('command update builds before switching and verifies or rolls back the container', () => {
    assert.match(updateScriptSource, /docker compose build webssh/);
    assert.match(updateScriptSource, /docker compose up -d --no-deps webssh/);
    assert.match(updateScriptSource, /wait_for_webssh/);
    assert.match(updateScriptSource, /Version: \$expected_version/);
    assert.match(updateScriptSource, /rollback_service/);
    assert.match(updateScriptSource, /previous WebSSH image has been restored/);
});

test('large SFTP downloads use the native save picker and verify bytes before committing', () => {
    const confirmSource = extractFunction('confirmSftpDownload');
    const writerSource = extractFunction('sftpDownloadWriter');
    const runSource = extractFunction('runSftpDownload');
    assert.match(confirmSource, /window\.showSaveFilePicker/);
    assert.match(confirmSource, /startSftpDownload\(session, request\.path, request\.size, request\.name, fileHandle, request\.isDirectory\)/);
    assert.match(writerSource, /fileHandle\.createWritable/);
    assert.ok(runSource.indexOf('verifySftpDownloadSize(download);') < runSource.indexOf('writer.close()'));
    assert.match(runSource, /abortSftpDownloadWriter\(download/);
    assert.match(runSource, /try \{ controller\.abort\(\); \} catch/);
    assert.match(runSource, /if \(download\.controller === controller\) download\.controller = null/);
});

test('native save picker cancellation keeps download confirmation open for retry', () => {
    const source = extractFunction('confirmSftpDownload');
    assert.match(source, /if \(err && err\.name === 'AbortError'\) return;/);
    assert.match(source, /confirmButton\.disabled = false/);
    assert.ok(source.indexOf("err.name === 'AbortError'") < source.indexOf('hideSftpDownloadConfirm();', source.indexOf('.catch')));
});

test('new remote files reveal the editor when SFTP covers a narrow workspace', () => {
    const prepareSource = extractFunction('prepareRemoteEditorWorkspace');
    const newFileSource = extractFunction('openNewRemoteFile');
    const existingFileSource = extractFunction('openRemoteEditor');
    assert.match(prepareSource, /panel\.getBoundingClientRect\(\)\.width >= termMain\.getBoundingClientRect\(\)\.width \* \.9/);
    assert.match(prepareSource, /panel\.classList\.remove\('open'\)/);
    assert.match(prepareSource, /remoteEditorLayerWidth\(\)/);
    assert.match(newFileSource, /prepareRemoteEditorWorkspace\(\)/);
    assert.match(existingFileSource, /prepareRemoteEditorWorkspace\(\)/);
});

test('an untouched new-file draft is still treated as unsaved', () => {
    const sandbox = loadFunctions(['remoteEditorIsDirty'], {});
    assert.equal(sandbox.remoteEditorIsDirty({ isNew: true, originalContent: '', textarea: { value: '' } }), true);
});

test('saving an empty new-file draft creates it and turns it into a normal editor', async () => {
    const request = deferred();
    const session = { id: 'session-1', _connected: true, sshInfo: 'ssh', sftpPath: '/tmp', _remoteEditorControllers: [] };
    const removedClasses = [];
    const editor = {
        sessionId: session.id, parentPath: '/tmp', path: '/tmp/new.txt', name: 'new.txt', isNew: true,
        targetPath: '', version: '', originalContent: '', saving: false, maxBytes: 1024,
        nameInput: { value: 'new.txt', readOnly: false, focus: () => {} }, subtitle: { textContent: '' },
        textarea: { value: '' }, el: { classList: { remove: (value) => removedClasses.push(value) } },
    };
    let sentBody;
    let refreshedPath = '';
    const sandbox = loadFunctions(
        ['utf8ByteLength', 'normalizeSftpDir', 'normalizeRemoteFilePath', 'remoteEditorPathLabel', 'sanitizeRemoteFileName', 'joinRemoteFilePath', 'remoteEditorSession', 'remoteEditorIsDirty', 'remoteEditorSetStatus', 'removeRemoteEditorController', 'saveRemoteEditor'],
        {
            sessions: [session], remoteEditors: [editor],
            getSessionById: (id) => id === session.id ? session : null,
            remoteEditorRequest: (url, body) => { sentBody = body; return request.promise; },
            remoteEditorUpdateMetrics: () => {}, showToast: () => {}, requestWasAborted: () => false,
            invalidateSftpDirectoryCache: () => {},
            sftpLoad: (path) => { refreshedPath = path; }, TextEncoder, AbortController, Promise,
        },
    );

    const saving = sandbox.saveRemoteEditor(editor, false);
    assert.equal(sentBody.path, '/tmp/new.txt');
    assert.equal(sentBody.targetPath, '');
    assert.equal(sentBody.create, true);
    assert.equal(editor.nameInput.readOnly, true);
    request.resolve({ version: 'created-v1' });
    assert.equal(await saving, true);
    assert.equal(editor.isNew, false);
    assert.equal(editor.version, 'created-v1');
    assert.equal(editor.nameInput.readOnly, true);
    assert.equal(refreshedPath, '/tmp');
    assert.deepEqual(removedClasses, ['is-new']);
});

test('remote editor blocks oversized content before sending a save request', () => {
    const source = extractFunction('saveRemoteEditor');
    assert.match(source, /sentBytes > editor\.maxBytes/);
    assert.match(source, /return Promise\.resolve\(false\);/);
});

test('remote editor indents selected lines without replacing selected content', () => {
    const sandbox = loadFunctions(
        ['replaceRemoteEditorText', 'indentRemoteEditorSelection'],
        {},
    );
    const textarea = {
        value: 'alpha\nbeta\ngamma',
        selectionStart: 2,
        selectionEnd: 8,
    };

    assert.equal(sandbox.indentRemoteEditorSelection(textarea, false), true);
    assert.equal(textarea.value, '    alpha\n    beta\ngamma');
    assert.equal(textarea.selectionStart, 6);
    assert.equal(textarea.selectionEnd, 16);

    assert.equal(sandbox.indentRemoteEditorSelection(textarea, true), true);
    assert.equal(textarea.value, 'alpha\nbeta\ngamma');
    assert.equal(textarea.selectionStart, 2);
    assert.equal(textarea.selectionEnd, 8);
});

test('remote editor keeps windows inside the resized workspace', () => {
    const layer = { clientWidth: 500, clientHeight: 300 };
    const style = {};
    const el = {
        style,
    };
    Object.defineProperties(el, {
        offsetWidth: { get: () => parseInt(style.width, 10) || 600 },
        offsetHeight: { get: () => parseInt(style.height, 10) || 400 },
        offsetLeft: { get: () => parseInt(style.left, 10) || 120 },
        offsetTop: { get: () => parseInt(style.top, 10) || 80 },
    });
    const sandbox = loadFunctions(
        ['clampRemoteEditorToLayer'],
        { document: { getElementById: () => layer } },
    );

    sandbox.clampRemoteEditorToLayer({ el, maximized: false });
    assert.equal(style.width, '500px');
    assert.equal(style.height, '300px');
    assert.equal(style.left, '0px');
    assert.equal(style.top, '0px');
});

test('remote editor workspace reserves the command input bar and SFTP panel', () => {
    const source = extractFunction('remoteEditorLayerWidth');
    assert.match(source, /commandBar\.getBoundingClientRect\(\)\.height/);
    assert.match(source, /layer\.style\.bottom/);
    assert.match(source, /panel\.getBoundingClientRect\(\)\.width/);
    assert.match(source, /layer\.style\.right/);
});

test('dirty remote editors install a browser close warning', () => {
    assert.match(appSource, /addEventListener\('beforeunload',[\s\S]*remoteEditors\.some\(remoteEditorIsDirty\)[\s\S]*event\.returnValue = '';/);
});

test('the unsaved editor prompt can be cancelled with Escape or its backdrop', () => {
    assert.match(appSource, /e\.key === 'Escape'[\s\S]*remoteEditorCloseModal\.classList\.contains\('show'\)[\s\S]*cancelRemoteEditorClose\(\)/);
    assert.match(appSource, /e\.target === remoteEditorCloseModal[\s\S]*cancelRemoteEditorClose\(\)/);
});

test('remote editor retries an unfinished initial load after SSH reconnects', () => {
    const source = extractFunction('handleRemoteEditorsSessionConnected');
    assert.match(source, /!editor\.loaded && !remoteEditorIsDirty\(editor\)/);
    assert.match(source, /scheduleRemoteEditorInitialLoad\(editor, session\)/);
});

test('reopening a failed remote editor retries its initial load', () => {
    const source = extractFunction('openRemoteEditor');
    assert.match(source, /if \(!existing\.loaded && !existing\.controller && !remoteEditorIsDirty\(existing\)\)/);
    assert.match(source, /loadRemoteEditor\(existing\)/);
});

test('remote editor stays read-only until the remote file loads successfully', () => {
    const createSource = extractFunction('createRemoteEditorElement');
    const loadSource = extractFunction('loadRemoteEditor');
    assert.match(createSource, /editor\.textarea\.readOnly = true;/);
    assert.match(loadSource, /editor\.textarea\.readOnly = true;/);
    assert.match(loadSource, /editor\.textarea\.readOnly = false;/);
    assert.match(loadSource, /再次点击编辑按钮重试/);
});

test('aborted initial loads are retried while the SSH session remains connected', () => {
    const loadSource = extractFunction('loadRemoteEditor');
    assert.match(loadSource, /editor\.retryInitialLoad = aborted;/);
    assert.match(loadSource, /scheduleRemoteEditorInitialLoad\(editor, session\)/);
});

test('duplicate imported script IDs are made unique', () => {
    const sandbox = loadFunctions(
        ['parseScriptUseCount', 'parseScriptLastUsed', 'legacyScriptBookmarkId', 'normalizeImportedScripts'],
        { MAX_SCRIPT_COMMAND_CHARS: 20000, MAX_SCRIPT_BOOKMARKS: 500, Date, isFinite, Math },
    );
    const result = sandbox.normalizeImportedScripts([
        { id: 'same', name: 'one', cmd: 'true' },
        { id: 'same', name: 'two', cmd: 'false' },
    ]);
    assert.equal(result.length, 2);
    assert.notEqual(result[0].id, result[1].id);
});

function loadPersonalBookmarkImportSandbox(currentScripts, currentCategories) {
    return loadFunctions(
        [
            'createScriptCategoryId', 'normalizeScriptCategories', 'cleanScriptCategoryReferences',
            'extractImportedScripts', 'extractImportedCategories', 'parseScriptUseCount',
            'parseScriptLastUsed', 'legacyScriptBookmarkId', 'normalizeImportedScripts',
            'importedScriptBookmarkMatches', 'mergeImportedScriptCategories',
            'scriptBookmarkKey', 'sortScriptBookmarks', 'buildImportedScriptWorkspace',
        ],
        {
            MAX_SCRIPT_COMMAND_CHARS: 20000,
            MAX_SCRIPT_BOOKMARKS: 500,
            MAX_SCRIPT_CATEGORIES: 100,
            SBK: 'webssh_script_bm',
            SCAT: 'webssh_script_categories',
            Date,
            isFinite,
            Math,
            window: { crypto: { randomUUID: () => 'generated-id' } },
            isScriptStorageCorrupt: () => false,
            loadScriptCategories: () => structuredClone(currentCategories),
            loadSortedScriptBookmarks: () => structuredClone(currentScripts),
        },
    );
}

test('personal bookmark import restores changed records with matching IDs and adds missing records', () => {
    const sandbox = loadPersonalBookmarkImportSandbox(
        [
            { id: 'script-1', name: 'Current name', cmd: 'echo current', categoryId: 'category-1' },
            { id: 'local-only', name: 'Local only', cmd: 'echo local' },
        ],
        [{ id: 'category-1', emoji: '🛠️', name: 'Current category', createdAt: 1 }],
    );
    const result = sandbox.buildImportedScriptWorkspace({
        type: 'script_bookmarks',
        scope: 'personal',
        categories: [{ id: 'category-1', emoji: '📦', name: 'Backup category', createdAt: 1 }],
        scripts: [
            { id: 'script-1', name: 'Backup name', cmd: 'echo backup', categoryId: 'category-1', useCount: 4, lastUsed: 20 },
            { id: 'script-2', name: 'Missing script', cmd: 'echo missing', categoryId: 'category-1' },
        ],
    });

    assert.equal(result.added, 1);
    assert.equal(result.updated, 1);
    assert.equal(result.categoryAdded, 0);
    assert.equal(result.categoryUpdated, 1);
    assert.equal(result.scripts.length, 3);
    assert.equal(result.scripts.find((item) => item.id === 'script-1').cmd, 'echo backup');
    assert.equal(result.scripts.find((item) => item.id === 'script-1').useCount, 4);
    assert.equal(result.scripts.find((item) => item.id === 'local-only').cmd, 'echo local');
    assert.equal(result.categories.find((item) => item.id === 'category-1').name, 'Backup category');
});

test('reimporting an unchanged personal backup is recognized as already present', () => {
    const scripts = [{ id: 'script-1', name: 'Same', cmd: 'echo same', useCount: 2, lastUsed: 10 }];
    const categories = [{ id: 'category-1', emoji: '📦', name: 'Same category', createdAt: 1 }];
    const sandbox = loadPersonalBookmarkImportSandbox(scripts, categories);
    const result = sandbox.buildImportedScriptWorkspace({ scripts, categories });

    assert.equal(result.added, 0);
    assert.equal(result.updated, 0);
    assert.equal(result.categoryAdded, 0);
    assert.equal(result.categoryUpdated, 0);
    assert.equal(result.skipped, 1);
    assert.equal(result.categorySkipped, 1);
    assert.equal(result.sourceScriptCount, 1);
    assert.equal(result.sourceCategoryCount, 1);
});

test('the personal import UI reports an unchanged backup as already present instead of invalid', () => {
    const toasts = [];
    function FakeFileReader() { this.result = ''; }
    FakeFileReader.prototype.readAsText = function (file) {
        this.result = file.content;
        this.onload();
    };
    const sandbox = loadFunctions(
        ['classifyScriptBookmarkBackup', 'importScriptBookmarks'],
        {
            SBK: 'webssh_script_bm',
            SCAT: 'webssh_script_categories',
            FileReader: FakeFileReader,
            buildImportedScriptWorkspace: () => ({
                scripts: [{ id: 'script-1', name: 'Same', cmd: 'echo same' }],
                categories: [],
                added: 0,
                updated: 0,
                categoryAdded: 0,
                categoryUpdated: 0,
                capacitySkipped: 0,
                categoryCapacitySkipped: 0,
                sourceScriptCount: 1,
                sourceCategoryCount: 0,
            }),
            showToast: (message, type) => toasts.push({ message, type }),
            preserveScriptDrawerAfterCategoryChange: () => {},
            saveScriptWorkspaceAtomically: () => { throw new Error('unchanged backup must not be saved'); },
        },
    );
    const input = {
        files: [{ content: JSON.stringify({ type: 'script_bookmarks', scope: 'personal', scripts: [{ id: 'script-1', name: 'Same', cmd: 'echo same' }] }) }],
        value: 'selected',
    };

    sandbox.importScriptBookmarks(input);

    assert.equal(toasts.length, 1);
    assert.equal(toasts[0].type, 'info');
    assert.match(toasts[0].message, /已全部存在，无需重复导入/);
    assert.equal(input.value, '');
});

test('personal and site bookmark backup files are classified into separate scopes', () => {
    const sandbox = loadFunctions(
        ['classifyScriptBookmarkBackup'],
        { SBK: 'scripts', SCAT: 'categories' },
    );
    assert.equal(sandbox.classifyScriptBookmarkBackup({ type: 'script_bookmarks', scope: 'personal', scripts: [] }), 'personal');
    assert.equal(sandbox.classifyScriptBookmarkBackup([{ name: 'legacy', cmd: 'true' }]), 'personal');
    assert.equal(sandbox.classifyScriptBookmarkBackup({ type: 'site_script_bookmarks_backup', scope: 'site', users: [] }), 'site');
    assert.equal(sandbox.classifyScriptBookmarkBackup({ users: [{ username: 'admin', scripts: [], categories: [] }] }), 'site');
    assert.equal(sandbox.classifyScriptBookmarkBackup({ hello: 'world' }), 'unknown');
});

test('new personal exports carry an explicit personal scope and cannot be confused with site backups', () => {
    const source = extractFunction('exportScriptBookmarks');
    assert.match(source, /type:\s*'script_bookmarks'/);
    assert.match(source, /scope:\s*'personal'/);
    assert.match(source, /version:\s*3/);
    assert.match(source, /account:\s*scriptAccountName\(currentAccount\)/);
    assert.match(extractFunction('importScriptBookmarks'), /全站书签备份，不能导入到个人书签/);
    assert.match(extractFunction('importScriptBookmarks'), /已全部存在，无需重复导入/);
    assert.match(extractFunction('importScriptBookmarks'), /result\.updated \|\| result\.categoryUpdated/);
    assert.match(extractFunction('importSiteScriptBookmarks'), /个人书签备份，不能用于全站恢复/);
    assert.match(extractFunction('importSiteScriptBookmarks'), /file\.size > MAX_SITE_SCRIPT_BACKUP_BYTES/);
});

test('site bookmark backup controls are administrator-only and include a restore confirmation', () => {
    assert.match(indexSource, /id="siteBookmarkBackupSection" hidden/);
    assert.match(indexSource, /id="siteBookmarkRestoreModal"/);
    assert.match(indexSource, /不会包含密码、会话或 SSH 连接信息/);
    assert.match(indexSource, /只覆盖当前网站中同名用户的书签/);
    const source = extractFunction('updateAccountUI');
    assert.match(source, /siteBackupSection\.hidden = !isAdminAccount/);
    assert.match(extractFunction('confirmSiteScriptRestore'), /cancelPendingScriptSync\(\)/);
    assert.match(extractFunction('confirmSiteScriptRestore'), /\/api\/admin\/bookmarks\/restore/);
});

test('site restore responses force stale clients to adopt the restored cloud workspace', () => {
    const source = extractFunction('syncScriptBookmarks');
    assert.match(source, /err\.code === 'workspace_restored'/);
    assert.match(source, /scriptSyncSnapshotIsCurrent\(snapshot\)/);
    assert.match(source, /saveScriptWorkspaceAtomically\(restoredScripts, restoredCategories, restoredAt, restored\.revision, true\)/);
    assert.match(source, /管理员已恢复全站书签/);
});

test('bookmark manager uses separated sections and a stable statistics grid', () => {
    assert.match(styleSource, /\.script-manager-card\{width:720px/);
    assert.match(styleSource, /\.script-manager-summary\{display:grid;grid-template-columns:repeat\(3,minmax\(0,1fr\)\)/);
    assert.match(styleSource, /\.site-backup-actions\{grid-template-columns:repeat\(2,1fr\)\}/);
    assert.match(styleSource, /\.site-bookmark-restore-overlay\{z-index:1180\}/);
});

// ==================== 顶栏设置收纳 / 连接分享 / 剪贴板 ====================

// 上一版改动曾经把新增的中文写成了 "????"，并引用了一个根本不存在的 share.js，
// 结果 5 个 onclick 函数全是 ReferenceError。这条测试就是为了让同类事故再也过不了 CI。
test('index.html carries no mojibake placeholders and every inline handler resolves', () => {
    assert.equal(indexSource.includes('???'), false, 'index.html 里出现了 ??? 占位符，说明中文被写坏了');

    const referenced = [...indexSource.matchAll(/<script src="\/static\/js\/([^?"]+)/g)].map((m) => m[1]);
    assert.ok(referenced.includes('share.js'));
    for (const file of referenced) {
        assert.ok(
            fs.existsSync(path.join(__dirname, '..', 'public', 'static', 'js', file)),
            'index.html 引用了不存在的脚本 ' + file
        );
    }

    const scriptSource = referenced.map(file => fs.readFileSync(path.join(__dirname, '..', 'public', 'static', 'js', file), 'utf8')).join('\n');
    const builtin = new Set(['if', 'for', 'while', 'return', 'typeof', 'alert', 'confirm',
        'Number', 'String', 'parseInt', 'parseFloat', 'JSON', 'Math', 'Boolean', 'Array', 'Object']);
    const handlers = new Set();
    for (const attr of indexSource.matchAll(/\bon(?:click|change|input|submit|keydown)\s*=\s*"([^"]+)"/g)) {
        for (const call of attr[1].matchAll(/([A-Za-z_$][\w$]*)\s*\(/g)) handlers.add(call[1]);
    }
    assert.ok(handlers.size > 100, '内联事件解析异常，只找到 ' + handlers.size + ' 个调用');

    const missing = [...handlers].filter((name) => {
        if (builtin.has(name)) return false;
        return !scriptSource.includes('function ' + name + '(') &&
            !scriptSource.includes('var ' + name + ' =') &&
            !scriptSource.includes('const ' + name + ' =') &&
            !scriptSource.includes('window.' + name + ' =');
    });
    assert.deepEqual(missing, [], '这些 HTML 内联函数没有对应定义: ' + missing.join(', '));
});

test('toolbar collapses display options into a settings dropdown', () => {
    // 字体与配色控件必须落在下拉菜单内部，不能再散在工具栏上。
    const menuStart = indexSource.indexOf('id="connectionSettingsMenu"');
    const menuEnd = indexSource.indexOf('<div class="topbar-sep"></div>', menuStart);
    assert.ok(menuStart > 0 && menuEnd > menuStart);
    const menu = indexSource.slice(menuStart, menuEnd);
    assert.match(menu, /changeFontSize\(-1\)/);
    assert.match(menu, /changeFontSize\(1\)/);
    assert.match(menu, /id="fgSwatches"/);
    assert.match(menu, /id="cursorSwatches"/);
    assert.match(menu, /openRdpSettings\(\)/);
    assert.match(menu, /toggleRdpFullscreen\(\)/);
    assert.match(menu, /resetTermColors\(\)/);

    // 配色不再是嵌套在下拉里的第二层弹层，否则两层 .color-panel 定位会打架。
    assert.equal(indexSource.includes('id="colorPanel"'), false);
    assert.match(indexSource, /class="connection-settings-colors" id="connectionSettingsColors"/);
    assert.match(shareSource, /function toggleConnectionSettingsMenu\(\)/);
    assert.match(shareSource, /renderSwatches\(\)/);

    // 分享按钮留在工具栏上，和重连、断开并排。
    assert.match(indexSource, /id="connectionShareButton"[^>]*onclick="openConnectionShareModal\(\)"/);
});

test('sharing reuses the existing #ssh= direct-login format and strips trustScope', () => {
    assert.match(shareSource, /function buildConnectionSharePayload\(session\)/);
    // trustScope 是本机的主机密钥信任域，跟着链接外传等于把信任决定强加给接收方。
    assert.match(shareSource, /delete decoded\.trustScope/);
    // SSH 侧通过 app.js 内存直连函数 connectSshFromPayload 发起连接，不将解密凭据写回 URL/DOM。
    assert.match(shareSource, /connectSshFromPayload\(payload\.data\)/);
    assert.match(appSource, /function connectSshFromPayload\(raw\)/);
});

test('plaintext sharing is gone: every link is revocable and expires', () => {
    // 明文链接把凭据直接编码在 # 里，既无法撤销也无法过期，与「24 小时全部
    // 失效、随时可删」的规则冲突，因此整个模式被移除。
    assert.equal(/function buildPlainShareLink/.test(shareSource), false);
    assert.equal(/connectionShareIsPrivateMode/.test(shareSource), false);
    assert.equal(indexSource.includes('connectionShareModePlain'), false);
    assert.equal(indexSource.includes('connectionShareModePrivate'), false);
    // 旧的明文链接要给出明确提示，而不是安静地不反应。
    assert.match(shareSource, /旧版明文分享链接，已停用/);
});

test('sharing keeps the key in the fragment and only uploads ciphertext', () => {
    assert.match(shareSource, /AES-GCM/);
    assert.match(shareSource, /generateKey/);
    // 上传体里只能有密文、IV 和不含密码的说明文字，绝不能出现凭据字段。
    const upload = shareSource.slice(shareSource.indexOf("fetch('/api/share'"), shareSource.indexOf('function copyConnectionShareLink'));
    assert.match(upload, /ciphertext: encrypted\.ciphertext/);
    assert.match(upload, /iv: encrypted\.iv/);
    assert.equal(/password|privateKey/.test(upload), false, '上传体里不应出现明文凭据字段');
    // 密钥拼在 # 之后，浏览器不会把 fragment 发给服务器。
    assert.match(shareSource, /CONNECTION_SHARE_PATH_PREFIX \+ data\.token \+ '#k=' \+ encrypted\.key/);
    // 非安全上下文下 crypto.subtle 不存在，必须明确禁用而不是假装加密。
    assert.match(shareSource, /function connectionShareCryptoAvailable\(\)/);
    assert.match(shareSource, /当前站点不是 HTTPS/);
});

test('share history is listed locally and revocable server-side', () => {
    // 完整链接（含解密密钥）只能留在本机：服务端没有密钥，拼不出链接。
    assert.match(shareSource, /CONNECTION_SHARE_HISTORY_KEY/);
    assert.match(shareSource, /function rememberConnectionShare\(entry, scope\)/);
    assert.match(shareSource, /function forgetConnectionShare\(token, scope\)/);
    assert.match(shareSource, /function renderConnectionShareHistory\(\)/);
    assert.match(shareSource, /function deleteConnectionShare\(id, token\)/);
    assert.match(shareSource, /'\/api\/shares'/);
    assert.match(shareSource, /'\/api\/shares\/' \+ encodeURIComponent\(id\)/);
    // 本地记录也要受 24 小时上限约束，不能比服务端记录活得久。
    assert.match(shareSource, /CONNECTION_SHARE_MAX_TTL = 24 \* 60 \* 60 \* 1000/);
    // 服务端已经没有这条记录时（404），本地也要一并清掉。
    assert.match(shareSource, /r\.status !== 404/);
    assert.match(indexSource, /id="connectionShareHistoryList"/);
    assert.match(indexSource, /onclick="toggleConnectionShareHistory\(\)"/);
    // 服务端列表是权威：阅后即焚被对方打开烧掉、别处删除、过期，服务端都不再
    // 返回，本地记录必须跟着清，否则生成端历史里会一直挂着一条死链。
    const render = shareSource.slice(shareSource.indexOf('function renderConnectionShareHistory'));
    const renderBody = render.slice(0, render.indexOf('\nfunction '));
    assert.match(renderBody, /alive\[entry\.id\] = true/);
    assert.match(renderBody, /!item\.id \|\| alive\[item\.id\]/);
    assert.match(renderBody, /writeConnectionShareHistory\(pruned, identity\.scope\)/);
    // 登录/登出后列表内容会变，弹窗开着时要重画。
    assert.match(appSource, /shareModal\.classList\.contains\('show'\)\) renderConnectionShareHistory\(\)/);
});

test('RDP clipboard failures are queued for a user gesture instead of being swallowed', () => {
    // 旧实现两个回调都是 .catch(function () { }) 静默吞掉，双向都不通且毫无提示。
    assert.match(rdpSource, /function rdpPaste\(session\)/);
    assert.match(rdpSource, /function rdpCopy\(session\)/);
    assert.match(rdpSource, /session\._remoteClipboardText = text/);
    assert.match(rdpSource, /setRdpClipboardPending\(session, true\)/);
    assert.match(rdpSource, /canvas\.addEventListener\('focus', onFocusSyncClipboard\)/);
    assert.match(rdpSource, /canvas\.removeEventListener\('focus', onFocusSyncClipboard\)/);
    assert.match(rdpSource, /function openRdpManualPaste\(session\)/);

    // app.js 必须真的能找到 rdpPaste / rdpCopy，否则按钮点了就报错。
    assert.match(appSource, /typeof rdpPaste === 'function'/);
    assert.match(appSource, /typeof rdpCopy === 'function'/);

    // 手动粘贴兜底框由两种协议共用，不再写死 SSH。
    assert.match(appSource, /function openClipboardPasteFallback\(handlers\)/);
    assert.match(appSource, /function openSshClipboardPasteFallback\(session\)/);

    // 复制/粘贴按钮不再是 term-only，RDP 标签页下也要能点。
    assert.match(indexSource, /id="termCopyBtn"/);
    assert.match(indexSource, /id="termPasteBtn"/);
    assert.equal(/id="termPasteBtn"[^>]*term-only/.test(indexSource), false);
    assert.match(appSource, /function updateClipboardControls\(session\)/);
});

test('the copy/paste shortcuts reach RDP tabs', () => {
    const shortcut = appSource.slice(appSource.indexOf('// 复制/粘贴快捷键'));
    const block = shortcut.slice(0, shortcut.indexOf('});') + 3);
    assert.ok(block.length > 0, '找不到全局快捷键监听器');
    assert.match(block, /key === 'V'.*termPaste\(\)/s);
    assert.match(block, /key === 'C'.*termCopy\(\)/s);
    // 更早的版本在 RDP 标签页上直接 return，快捷键对远程桌面完全失效。
    assert.equal(/kind === 'rdp'\) return/.test(block), false);
    // RDP 画面聚焦时事件到不了 document，那条路径由 rdp.js 就地拦截，
    // 这里只需确认注释交代了分工，避免以后有人误以为这一处就够了。
    assert.match(block, /stopPropagation/);
});

test('the add-connection card is about 30% smaller than a standard modal', () => {
    assert.match(styleSource, /\.modal-card\{width:360px/);
    assert.match(styleSource, /\.add-tab-card \{\s*width: min\(300px, 94vw\)/);
    assert.match(styleSource, /\.add-tab-body \.input-wrapper input \{[^}]*height: 28px/);
    assert.match(styleSource, /\.add-tab-card > \.add-tab-body \{[^}]*padding: 8px 10px/);
});

test('the private-share short link is not mistaken for a legacy credential path', () => {
    const sandbox = {
        window: {}, location: { pathname: '/', hash: '' },
        isPrivateKey: (v) => String(v).includes('BEGIN'),
        safeDecodeURIComponent: (v) => { try { return decodeURIComponent(v); } catch (e) { return v; } },
        normalizePortValue: (v, fallback) => (/^\d+$/.test(v) ? parseInt(v, 10) : fallback),
        parseHostPortInput: (raw, fallbackPort) => {
            const text = String(raw || '');
            const m = text.match(/^(.*):(\d+)$/);
            if (m) return { host: m[1], port: parseInt(m[2], 10) };
            return { host: text, port: fallbackPort };
        }
    };
    loadFunctions(['parseUrlLoginPath'], sandbox);

    // /s/<token> 正好落进旧式的「ip/password」两段格式。误判的后果有两个：
    // 开了旧路径登录会去连一台叫 "s" 的主机；没开则误报「旧式快速登录已禁用」，
    // 并把地址栏连同 fragment 里的解密密钥一起清掉，分享链接直接打不开。
    assert.equal(sandbox.parseUrlLoginPath('/s/rcrumXrY65yF0naKyIBBmMZG'), null);
    assert.equal(sandbox.parseUrlLoginPath('/s/rcrumXrY65yF0naKyIBBmMZG/'), null);

    // 真正的旧式路径必须仍然被识别，别把守卫做过头。
    const legacy = sandbox.parseUrlLoginPath('/192.168.1.1/mypassword12345678');
    assert.equal(legacy.host, '192.168.1.1');
    assert.equal(legacy.pass, 'mypassword12345678');
    const threePart = sandbox.parseUrlLoginPath('/192.168.1.1/admin/secret');
    assert.equal(threePart.user, 'admin');
});

test('share links never route credentials through URL hash or history entries', () => {
    // 解密后的 SSH 凭据应直接经内存 connectSshFromPayload 发起连接，
    // 绝不写入 location.hash 或 history.replaceState('/#ssh=...')。
    const start = shareSource.indexOf('function connectionShareApplyPayload');
    const end = shareSource.indexOf('function connectionShareTokenFromPath');
    assert.ok(start > 0 && end > start);
    const apply = shareSource.slice(start, end)
        .split('\n').filter((line) => !line.trim().startsWith('//')).join('\n');
    assert.match(apply, /connectSshFromPayload\(payload\.data\)/);
    assert.equal(/location\.hash\s*=[^=]/.test(apply), false);
    assert.equal(/replaceState[^\n]*#ssh=/.test(apply), false);
});

// ==================== RDP 剪贴板快捷键与修饰键 ====================

test('RDP clipboard shortcuts are intercepted on the canvas, not via document bubbling', () => {
    // canvas 的 keydown 调用 stopPropagation，document 上的全局快捷键监听器
    // 永远收不到事件。RDP 使用时 canvas 一直是焦点，所以快捷键必须就地拦截，
    // 否则 Ctrl+Shift+V 在远程桌面里完全没反应。
    const input = rdpSource.slice(rdpSource.indexOf('function attachRdpInput'));
    const body = input.slice(0, input.indexOf('\nfunction '));
    assert.match(body, /function clipboardHotkeyAction\(e\)/);
    assert.match(body, /var action = clipboardHotkeyAction\(e\)/);
    assert.match(body, /if \(action === 'copy'\) rdpCopy\(session\)/);
    assert.match(body, /else rdpPaste\(session\)/);
    // 快捷键不能同时被当成普通按键发给远端
    assert.match(body, /swallowedHotkeys\[e\.code\] = true/);
    assert.match(body, /if \(swallowedHotkeys\[e\.code\]\)/);
    // 非英文布局下 e.key 未必是 C/V，必须认 e.code
    assert.match(body, /code === 'KeyC' \|\| key === 'C'/);
    assert.match(body, /code === 'KeyV' \|\| key === 'V'/);
    // 失焦要清掉待配对记录，否则下次同一个键的 keyup 会被误吞
    assert.match(body, /swallowedHotkeys = \{\};[\s\S]{0,120}releaseAllInputs/);
});

test('Command is remapped to Ctrl for the remote Windows desktop', () => {
    // Mac 的 ⌘ 报成 MetaLeft，原样发过去是 Win 键，⌘+C 会弹开始菜单而不是复制。
    const input = rdpSource.slice(rdpSource.indexOf('function attachRdpInput'));
    const body = input.slice(0, input.indexOf('\nfunction '));
    assert.match(body, /function scancodeFor\(e\)/);
    assert.match(body, /rdpMapsMetaToCtrl\(\)/);
    assert.match(body, /code === 'MetaLeft'\) code = 'ControlLeft'/);
    assert.match(body, /code === 'MetaRight'\) code = 'ControlRight'/);
    // 按下和抬起都要走同一套映射，否则会留下按下未松开的 Ctrl
    assert.match(body, /keyPressed\(scancode\)/);
    assert.match(body, /keyReleased\(scancode\)/);
    assert.equal(/RDP_SCANCODES\[e\.code\]/.test(body), false, '仍有绕过 scancodeFor 的直接查表');
});

test('the clipboard modifier is configurable and cached per keystroke', () => {
    assert.match(rdpSource, /clipboardModifier: 'auto'/);
    assert.match(rdpSource, /function rdpIsApplePlatform\(\)/);
    assert.match(rdpSource, /function rdpClipboardModifierIsMeta\(\)/);
    assert.match(rdpSource, /function rdpClipboardModifierLabel\(\)/);
    // rdpSettings() 每次都要同步读 localStorage 并 JSON.parse，而这个判断
    // 在每次按键上会被问到两次，不缓存会变成可感知的输入延迟。
    assert.match(rdpSource, /rdpClipboardModifierCache/);
    assert.match(rdpSource, /function invalidateRdpClipboardModifierCache\(\)/);
    assert.match(rdpSource, /safeStorageSet\(RDP_SETTINGS_KEY[\s\S]{0,80}invalidateRdpClipboardModifierCache\(\)/);

    // 设置界面与读写往返
    assert.match(indexSource, /id="rdpClipboardModifier"/);
    assert.match(indexSource, /<option value="auto">/);
    assert.match(indexSource, /<option value="ctrl">/);
    assert.match(indexSource, /<option value="meta">/);
    assert.match(rdpSource, /getElementById\('rdpClipboardModifier'\)\.value = s\.clipboardModifier/);
    assert.match(rdpSource, /clipboardModifier: document\.getElementById\('rdpClipboardModifier'\)\.value/);

    // 全局快捷键监听器也要跟着修饰键设置走，不能写死 ctrlKey
    const shortcut = appSource.slice(appSource.indexOf('// 复制/粘贴快捷键'));
    const block = shortcut.slice(0, shortcut.indexOf('});') + 3);
    assert.match(block, /rdpClipboardModifierIsMeta/);
    assert.match(block, /wantMeta \? \(e\.metaKey && !e\.ctrlKey\) : \(e\.ctrlKey && !e\.metaKey\)/);
});

test('auto clipboard sync never echoes remote content back to the remote', () => {
    // 远端复制 → 我们写进本地剪贴板 → 用户点画面触发同步 → 又推回远端，
    // 会把远端剪贴板覆盖成同一份，中间还可能盖掉远端更新的复制结果。
    const push = rdpSource.slice(rdpSource.indexOf('function pushLocalClipboardToRdp'));
    const body = push.slice(0, push.indexOf('\nfunction '));
    assert.match(body, /opts\.silent && text === session\._remoteClipboardText/);
    // 剪贴板通道关掉时要明确说明，而不是静默失败
    assert.match(body, /session\.rdpSettings\.clipboard === false/);
    assert.match(body, /剪贴板同步已关闭/);
});

test('RDP login failures ask for credentials instead of retrying the same password', () => {
    // 只给「重新连接」是没用的——它会拿着同一份错密码再试一次。
    assert.match(rdpSource, /function isRdpAuthFailure\(message\)/);
    assert.match(rdpSource, /function showRdpAuthRetryModal\(session\)/);
    assert.match(rdpSource, /function submitRdpAuthRetry\(\)/);
    // 用户名预填省得重打，密码必须清空。
    assert.match(rdpSource, /getElementById\('rdpRetryUser'\)\.value = session\.username/);
    assert.match(rdpSource, /getElementById\('rdpRetryPass'\)\.value = ''/);
    // 认证失败时覆盖层的主按钮换成重填凭据。
    assert.match(rdpSource, /var authFailed = isRdpAuthFailure\(text\)/);
    assert.match(rdpSource, /重新输入账号密码/);
    // 握手阶段和连上后被踢两条路径都要触发。
    assert.match(rdpSource, /if \(isRdpAuthFailure\(message\)\) handleRdpAuthFailure\(session, message\)/);
    assert.match(rdpSource, /if \(isRdpAuthFailure\(reason\)\) handleRdpAuthFailure\(session, reason\)/);
    assert.match(indexSource, /id="rdpAuthRetryModal"/);
    assert.match(indexSource, /id="rdpRetryDomain"/);
    // 切走 RDP 标签时两个协议的重试框都不能串台。
    assert.match(appSource, /hideSSHAuthRetryModal\(false\);[\s\S]{0,200}updateRdpAuthRetryModalForActive\(\)/);
    // 改完密码按回车就能提交，不用伸手去点按钮（SSH 侧早就有，RDP 漏了）。
    assert.match(appSource, /\['rdpRetryHost', 'rdpRetryPort', 'rdpRetryUser', 'rdpRetryDomain', 'rdpRetryPass'\]/);
    assert.match(appSource, /e\.key === 'Enter' && typeof submitRdpAuthRetry === 'function'\) submitRdpAuthRetry\(\)/);
});

function createRdpRelayHarness() {
    const elements = new Map();
    const storage = new Map();
    const requests = [];
    function element(id) {
        if (!elements.has(id)) elements.set(id, { value: '', checked: false, classList: { add() {} } });
        return elements.get(id);
    }
    const sandbox = loadFunctions(
        ['saveRdpSettings', 'openRdpSettings', 'activeRdpRelay', 'rdpRelayConfig', 'requestRdpCredential'],
        {
            RDP_SETTINGS_KEY: 'settings', RDP_RELAY_KEY: 'relay', rdpPendingRelay: null,
            activeIdx: -1, sessions: [], AbortController,
            document: { getElementById: element },
            rdpSettings: () => ({ openInNewWindow: false }),
            safeStorageGet: (key) => storage.get(key),
            safeStorageSet: (key, value) => { storage.set(key, value); return true; },
            safeStorageRemove: (key) => storage.delete(key),
            invalidateRdpClipboardModifierCache() {}, updateRdpQuickSummary() {},
            applyRdpToolbarMode() {}, activeRdpSession: () => null, closeRdpSettings() {}, showToast() {},
            onRdpResolutionChange() {}, onRdpRelayKindChange() {},
            fetch: (url, options) => {
                requests.push({ url, body: JSON.parse(options.body) });
                return Promise.resolve({ ok: true, json: () => Promise.resolve({ Msg: 'success', Data: {} }) });
            },
        }, rdpSource,
    );
    element('rdpRelayHost').value = 'relay.example';
    element('rdpRelayPort').value = '22';
    element('rdpRelayUser').value = 'relay-user';
    return { sandbox, storage, requests, element };
}

for (const scenario of [
    { kind: 'ssh', field: 'rdpRelayPass', property: 'password' },
    { kind: 'ssh', field: 'rdpRelayKey', property: 'privateKey' },
    { kind: 'socks5', field: 'rdpRelayPass', property: 'password' },
]) {
    test('unremembered ' + scenario.kind + ' relay retains its ' + scenario.property + ' for the current connection', async () => {
        const harness = createRdpRelayHarness();
        harness.element('rdpRelayKind').value = scenario.kind;
        harness.element(scenario.field).value = 'in-memory-secret';
        harness.sandbox.saveRdpSettings();
        const relay = harness.sandbox.activeRdpRelay();
        await harness.sandbox.requestRdpCredential({ hostname: 'desktop.example', port: 3389, relay });
        assert.equal(harness.storage.has('relay'), false);
        assert.equal(harness.requests[0].body.relay[scenario.property], 'in-memory-secret');
        harness.sandbox.openRdpSettings();
        assert.equal(harness.element(scenario.field).value, 'in-memory-secret');
        assert.equal(harness.element('rdpRememberRelay').checked, false);
    });
}

test('remembering a relay persists non-secret route fields without storing plaintext passwords, and disabling removes both', () => {
    const harness = createRdpRelayHarness();
    harness.element('rdpRelayKind').value = 'ssh';
    harness.element('rdpRelayPass').value = 'remembered-secret';
    harness.element('rdpRememberRelay').checked = true;
    harness.sandbox.saveRdpSettings();
    const persisted = JSON.parse(harness.storage.get('relay'));
    assert.equal(persisted.kind, 'ssh');
    assert.equal(persisted.password, undefined);
    assert.equal(harness.sandbox.activeRdpRelay().password, 'remembered-secret');
    harness.element('rdpRelayKind').value = 'none';
    harness.element('rdpRememberRelay').checked = false;
    harness.sandbox.saveRdpSettings();
    assert.equal(harness.storage.has('relay'), false);
    assert.equal(harness.sandbox.activeRdpRelay().kind, 'none');
});

function createRdpConnectionHarness() {
    const loading = deferred();
    const credentials = [];
    const connections = [];
    const errors = [];
    const state = { inputAttachments: 0, inputCleanups: 0 };
    const session = {
        id: 'rdp-session', hostname: 'desktop.example', port: 3389, username: 'user', password: 'secret',
        rdpSettings: { clipboard: false, dynamicResize: false, startFullscreen: false },
        canvas: { style: {}, focus() {} }, resizeObs: { disconnect() {} },
        rdpSession: null, _closing: false, _connected: false, _connectGeneration: 0,
    };
    class SessionBuilder {
        connect() {
            const request = deferred();
            connections.push(request);
            return request.promise;
        }
    }
    for (const name of ['username', 'password', 'serverDomain', 'destination', 'proxyAddress', 'authToken',
        'desktopSize', 'renderCanvas', 'extension', 'setCursorStyleCallbackContext', 'setCursorStyleCallback', 'canvasResizedCallback']) {
        SessionBuilder.prototype[name] = function () { return this; };
    }
    const module = { SessionBuilder, DesktopSize: class {}, Extension: class {} };
    const sandbox = loadFunctions(
        ['cancelRdpConnectionAttempt', 'rdpConnectionIsCurrent', 'discardRdpClient', 'connectRdpSession',
            'requestRdpCredential', 'startRdpConnection', 'handleRdpSessionEnd', 'closeRdpSession', 'reconnectRdpTab'],
        {
            sessions: [session], AbortController, navigator: {}, location: { protocol: 'https:', host: 'webssh.example' },
            loadRdpWasm: () => loading.promise, setRdpOverlay() {}, setStatus() {}, renderTabs() {},
            activeRdpSession: () => session, rdpTargetSize: () => ({ width: 800, height: 600 }),
            applyRdpCanvasScale() {}, isRdpAuthFailure: () => false,
            rdpErrorText: (target, error) => error.message, showToast: (message) => errors.push(message),
            attachRdpInput: () => { state.inputAttachments++; return () => { state.inputCleanups++; }; },
            fetch: (url, options) => {
                const request = deferred();
                credentials.push({ request, signal: options.signal });
                return request.promise;
            },
        }, rdpSource,
    );
    function client() {
        const running = deferred();
        const counts = { shutdown: 0, free: 0, run: 0 };
        const instance = {
            desktopSize: () => ({ width: 800, height: 600 }),
            run: () => { counts.run++; return running.promise; },
            shutdown: () => { counts.shutdown++; },
            free: () => { counts.free++; },
        };
        return { instance, running, counts };
    }
    async function finishCredential(index) {
        credentials[index].request.resolve({ ok: true, json: () => Promise.resolve({ Msg: 'success', Data: { credential: 'ticket' } }) });
        await flushPromises();
    }
    function close() {
        sandbox.closeRdpSession(session);
        sandbox.sessions.splice(0, 1);
    }
    return { sandbox, session, loading, module, credentials, connections, errors, state, client, finishCredential, close };
}

test('closing RDP during module loading never requests credentials or starts a connection', async () => {
    const harness = createRdpConnectionHarness();
    const connecting = harness.sandbox.connectRdpSession(harness.session);
    harness.close();
    harness.loading.resolve(harness.module);
    await connecting;
    assert.equal(harness.credentials.length, 0);
    assert.equal(harness.connections.length, 0);
    assert.equal(harness.session._connected, false);
    assert.deepEqual(harness.errors, []);
});

test('closing RDP aborts its credential request and ignores a late successful response', async () => {
    const harness = createRdpConnectionHarness();
    const connecting = harness.sandbox.connectRdpSession(harness.session);
    harness.loading.resolve(harness.module);
    await flushPromises();
    harness.close();
    assert.equal(harness.credentials[0].signal.aborted, true);
    await harness.finishCredential(0);
    await connecting;
    assert.equal(harness.connections.length, 0);
    assert.equal(harness.session._credentialController, null);
    assert.deepEqual(harness.errors, []);
});

test('a failed RDP credential request after close cannot repaint an error', async () => {
    const harness = createRdpConnectionHarness();
    const connecting = harness.sandbox.connectRdpSession(harness.session);
    harness.loading.resolve(harness.module);
    await flushPromises();
    harness.close();
    harness.credentials[0].request.reject(new Error('aborted'));
    await connecting;
    assert.deepEqual(harness.errors, []);
});

test('closing RDP during the handshake shuts down and frees a late client without running it', async () => {
    const harness = createRdpConnectionHarness();
    const connecting = harness.sandbox.connectRdpSession(harness.session);
    harness.loading.resolve(harness.module);
    await flushPromises();
    await harness.finishCredential(0);
    harness.close();
    const late = harness.client();
    harness.connections[0].resolve(late.instance);
    await connecting;
    assert.deepEqual(late.counts, { shutdown: 1, free: 1, run: 0 });
    assert.equal(harness.state.inputAttachments, 0);
    assert.equal(harness.session.rdpSession, null);
    assert.equal(harness.session._connected, false);
});

test('a late RDP handshake cannot replace the client created by a newer retry', async () => {
    const harness = createRdpConnectionHarness();
    const first = harness.sandbox.connectRdpSession(harness.session);
    harness.loading.resolve(harness.module);
    await flushPromises();
    await harness.finishCredential(0);
    const retry = harness.sandbox.reconnectRdpTab();
    await flushPromises();
    await harness.finishCredential(1);
    const current = harness.client();
    harness.connections[1].resolve(current.instance);
    await retry;
    const stale = harness.client();
    harness.connections[0].resolve(stale.instance);
    await first;
    assert.equal(harness.session.rdpSession, current.instance);
    assert.equal(harness.session._connected, true);
    assert.deepEqual(stale.counts, { shutdown: 1, free: 1, run: 0 });
    assert.equal(harness.state.inputAttachments, 1);
});

test('termination of an old RDP client cannot disconnect its replacement', async () => {
    const harness = createRdpConnectionHarness();
    const first = harness.sandbox.connectRdpSession(harness.session);
    harness.loading.resolve(harness.module);
    await flushPromises();
    await harness.finishCredential(0);
    const previous = harness.client();
    harness.connections[0].resolve(previous.instance);
    await first;
    const retry = harness.sandbox.reconnectRdpTab();
    await flushPromises();
    await harness.finishCredential(1);
    const current = harness.client();
    harness.connections[1].resolve(current.instance);
    await retry;
    previous.running.reject(new Error('old connection ended'));
    await flushPromises();
    assert.equal(harness.session.rdpSession, current.instance);
    assert.equal(harness.session._connected, true);
    assert.equal(previous.counts.free, 1);
    assert.equal(harness.state.inputCleanups, 1);
    assert.deepEqual(harness.errors, []);
});

function createShareHistoryHarness() {
    const storage = new Map();
    const elements = new Map();
    const requests = [];
    const messages = [];
    const state = { failedKey: '', accountRefreshes: 0, copied: '' };
    function element(id) {
        if (!elements.has(id)) elements.set(id, { value: '', innerHTML: '', textContent: '', checked: false });
        return elements.get(id);
    }
    const sandbox = loadFunctions(
        ['connectionShareHistoryScope', 'connectionShareIdentitySnapshot', 'connectionShareIdentityIsCurrent', 'connectionShareResponseScope',
            'connectionShareHistoryStorageKey', 'readConnectionShareHistoryItems', 'readConnectionShareHistory',
            'writeConnectionShareHistory', 'rememberConnectionShare', 'forgetConnectionShare',
            'renderConnectionShareHistory', 'connectionShareRelativeTime', 'copyConnectionShareHistoryLink',
            'generateConnectionShareLink', 'deleteConnectionShare'],
        {
            CONNECTION_SHARE_HISTORY_KEY: 'share-history', CONNECTION_SHARE_MAX_TTL: 86400000,
            CONNECTION_SHARE_PATH_PREFIX: '/s/', connectionShareHistoryGeneration: 0,
            currentAccount: null, authStateGeneration: 0, connectionShareBusy: false,
            document: { getElementById: element }, esc: String, escAttr: String,
            safeStorageGet: (key) => storage.get(key),
            safeStorageSet: (key, value) => { if (key === state.failedKey) return false; storage.set(key, value); return true; },
            refreshAccountState: () => { state.accountRefreshes++; },
            connectionShareActiveSession: () => ({ hostname: 'server.example' }),
            buildConnectionSharePayload: () => ({ kind: 'ssh', data: {} }),
            connectionShareCryptoAvailable: () => true,
            encryptConnectionSharePayload: () => Promise.resolve({ ciphertext: 'encrypted', iv: 'iv', key: 'key' }),
            connectionShareSummaryText: () => 'SSH server.example',
            connectionShareOrigin: () => 'https://webssh.example',
            connectionShareSetBusy: (busy) => { sandbox.connectionShareBusy = busy; },
            copyConnectionShareLink: () => { state.copied = element('connectionShareUrl').value; },
            showToast: (message) => messages.push(message),
            fetch: (url, options) => {
                const request = deferred();
                requests.push({ request, url, options });
                return request.promise;
            },
        }, shareSource,
    );
    function account(username) {
        sandbox.currentAccount = username ? { username } : null;
        sandbox.authStateGeneration++;
        element('connectionShareUrl').value = '';
    }
    function record(id) {
        return {
            id, token: 'token-' + id, link: 'https://webssh.example/s/token-' + id + '#k=secret-' + id,
            label: id, createdAt: Date.now(), expiresAt: Date.now() + 3600000,
        };
    }
    function serverRecord(entry) {
        return { id: entry.id, label: entry.label, expiresAt: Math.floor(entry.expiresAt / 1000) };
    }
    function reply(index, body, status = 200) {
        requests[index].request.resolve({ ok: status >= 200 && status < 300, status, json: () => Promise.resolve(body) });
    }
    return { sandbox, storage, state, requests, messages, element, account, record, serverRecord, reply };
}

test('share history has separate account and guest storage scopes', () => {
    const harness = createShareHistoryHarness();
    for (const username of ['alice', 'bravo', '']) {
        harness.account(username);
        harness.sandbox.rememberConnectionShare(harness.record(username || 'guest'));
    }
    for (const username of ['alice', 'bravo', '']) {
        harness.account(username);
        const entries = harness.sandbox.readConnectionShareHistory();
        assert.equal(entries.length, 1);
        assert.equal(entries[0].id, username || 'guest');
    }
    assert.equal(harness.storage.has('share-history'), false);
});

test('a logged-out share list cannot expose or delete the previous account link', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const entry = harness.record('alice-link');
    harness.sandbox.rememberConnectionShare(entry);
    harness.account('');
    const listing = harness.sandbox.renderConnectionShareHistory();
    assert.doesNotMatch(harness.element('connectionShareHistoryList').innerHTML, /alice-link/);
    harness.reply(0, { ok: true, data: { loggedIn: false, items: [] } });
    await listing;
    assert.equal(harness.sandbox.readConnectionShareHistory('account:alice')[0].link, entry.link);
    harness.account('alice');
    const restored = harness.sandbox.renderConnectionShareHistory();
    harness.reply(1, { ok: true, data: { loggedIn: true, items: [harness.serverRecord(entry)] } });
    await restored;
    harness.sandbox.copyConnectionShareHistoryLink(entry.token);
    assert.equal(harness.state.copied, entry.link);
});

test('a stale share response cannot prune or repaint after switching accounts', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    harness.sandbox.rememberConnectionShare(harness.record('alice-link'));
    const first = harness.sandbox.renderConnectionShareHistory();
    harness.account('bravo');
    const bravo = harness.record('bravo-link');
    harness.sandbox.rememberConnectionShare(bravo);
    const second = harness.sandbox.renderConnectionShareHistory();
    harness.reply(1, { ok: true, data: { loggedIn: true, items: [harness.serverRecord(bravo)] } });
    await second;
    harness.reply(0, { ok: true, data: { loggedIn: true, items: [] } });
    await first;
    assert.equal(harness.sandbox.readConnectionShareHistory('account:alice').length, 1);
    assert.match(harness.element('connectionShareHistoryList').innerHTML, /bravo-link/);
    assert.doesNotMatch(harness.element('connectionShareHistoryList').innerHTML, /alice-link/);
});

test('share pruning removes known dead links but preserves links created during the request', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    harness.sandbox.rememberConnectionShare(harness.record('burned'));
    const listing = harness.sandbox.renderConnectionShareHistory();
    harness.sandbox.rememberConnectionShare(harness.record('created-later'));
    harness.reply(0, { ok: true, data: { loggedIn: true, items: [] } });
    await listing;
    const entries = harness.sandbox.readConnectionShareHistory();
    assert.equal(entries.length, 1);
    assert.equal(entries[0].id, 'created-later');
});

test('legacy share links migrate only when the current server list proves their ownership', async () => {
    const harness = createShareHistoryHarness();
    const alice = harness.record('legacy-alice');
    const guest = harness.record('legacy-guest');
    harness.storage.set('share-history', JSON.stringify([alice, guest]));
    const guestListing = harness.sandbox.renderConnectionShareHistory();
    assert.doesNotMatch(harness.element('connectionShareHistoryList').innerHTML, /legacy-/);
    harness.reply(0, { ok: true, data: { loggedIn: false, items: [harness.serverRecord(guest)] } });
    await guestListing;
    assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, guest.link);
    assert.deepEqual(JSON.parse(harness.storage.get('share-history')), [alice]);
    harness.account('alice');
    const accountListing = harness.sandbox.renderConnectionShareHistory();
    harness.reply(1, { ok: true, data: { loggedIn: true, items: [harness.serverRecord(alice)] } });
    await accountListing;
    assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, alice.link);
    assert.deepEqual(JSON.parse(harness.storage.get('share-history')), []);
    assert.equal(harness.sandbox.readConnectionShareHistory('guest')[0].link, guest.link);
});

test('failed share migration never removes the legacy key copy', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const entry = harness.record('legacy-alice');
    harness.storage.set('share-history', JSON.stringify([entry]));
    harness.state.failedKey = harness.sandbox.connectionShareHistoryStorageKey();
    const listing = harness.sandbox.renderConnectionShareHistory();
    harness.reply(0, { ok: true, data: { loggedIn: true, items: [harness.serverRecord(entry)] } });
    await listing;
    assert.equal(harness.storage.has(harness.state.failedKey), false);
    assert.deepEqual(JSON.parse(harness.storage.get('share-history')), [entry]);
});

test('a signed-in response during guest bootstrap cannot claim or prune account links', async () => {
    const harness = createShareHistoryHarness();
    const entry = harness.record('legacy-alice');
    harness.storage.set('share-history', JSON.stringify([entry]));
    const listing = harness.sandbox.renderConnectionShareHistory();
    harness.reply(0, { ok: true, data: { loggedIn: true, items: [harness.serverRecord(entry)] } });
    await listing;
    assert.equal(harness.state.accountRefreshes, 1);
    assert.equal(harness.sandbox.readConnectionShareHistory('guest').length, 0);
    assert.deepEqual(JSON.parse(harness.storage.get('share-history')), [entry]);
});

test('switching accounts during share encryption prevents an upload under the new identity', async () => {
    const harness = createShareHistoryHarness();
    const encryption = deferred();
    harness.sandbox.encryptConnectionSharePayload = () => encryption.promise;
    harness.account('alice');
    const generating = harness.sandbox.generateConnectionShareLink();
    harness.account('bravo');
    encryption.resolve({ ciphertext: 'encrypted', iv: 'iv', key: 'key' });
    await generating;
    assert.equal(harness.requests.length, 0);
    assert.equal(harness.sandbox.connectionShareBusy, false);
});

test('a share created before an account switch keeps its key in the original scope', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const generating = harness.sandbox.generateConnectionShareLink();
    await flushPromises();
    assert.equal(harness.requests[0].url, '/api/share');
    harness.account('bravo');
    harness.reply(0, { ok: true, data: { id: 'created-alice', token: 'token-alice', expiresAt: Math.floor(Date.now() / 1000) + 3600 } });
    await generating;
    assert.equal(harness.sandbox.readConnectionShareHistory().length, 0);
    assert.match(harness.sandbox.readConnectionShareHistory('account:alice')[0].link, /#k=key$/);
    assert.equal(harness.element('connectionShareUrl').value, '');
    assert.equal(harness.requests.length, 1);
});

test('a late share deletion removes only the initiating identity local record', async () => {
    const harness = createShareHistoryHarness();
    const alice = harness.record('alice-link');
    const bravo = harness.record('bravo-link');
    harness.sandbox.rememberConnectionShare(alice, 'account:alice');
    harness.sandbox.rememberConnectionShare(bravo, 'account:bravo');
    harness.account('alice');
    const deleting = harness.sandbox.deleteConnectionShare(alice.id, alice.token);
    harness.account('bravo');
    harness.reply(0, { ok: true, data: { historyScope: 'account:alice' } });
    await deleting;
    assert.equal(harness.sandbox.readConnectionShareHistory('account:alice').length, 0);
    assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, bravo.link);
    assert.equal(harness.requests.length, 1);
});

function createCorruptScriptSyncHarness(corruption) {
    const storage = new Map([
        ['scripts::alice', '[]'], ['categories::alice', '[]'],
        ['updated::alice', '123'], ['revision::alice', '4'],
    ]);
    const requests = [];
    const messages = [];
    if (corruption === 'json') storage.set('scripts::alice', '{broken');
    if (corruption === 'shape') storage.set('scripts::alice', '{}');
    if (corruption === 'categories') storage.set('categories::alice', '{broken');
    const sandbox = loadFunctions(
        ['safeStorageGet', 'storageReadIsUnavailable', 'scriptAccountName', 'scriptStorageKey',
            'isScriptStorageBaseKey', 'activeStorageKey', 'scriptStorageGet', 'markScriptStorageCorrupt',
            'loadBM', 'isScriptStorageCorrupt', 'getScriptUpdatedAt', 'getScriptRevision',
            'normalizeImportedScripts', 'sortScriptBookmarks', 'loadSortedScriptBookmarks',
            'normalizeScriptCategories', 'loadScriptCategories', 'captureScriptSyncSnapshot', 'syncScriptBookmarks'],
        {
            SBK: 'scripts', SCAT: 'categories', SBK_UPDATED: 'updated', SBK_REVISION: 'revision',
            currentAccount: { username: 'alice' }, scriptStorageCorrupt: {}, storageReadFailed: {}, scriptSyncGeneration: 0,
            MAX_SCRIPT_BOOKMARKS: 500, MAX_SCRIPT_CATEGORIES: 100, MAX_SCRIPT_COMMAND_CHARS: 20000,
            localStorage: { getItem: (key) => {
                if (corruption === 'unavailable' && key === 'scripts::alice') throw new Error('storage unavailable');
                return storage.has(key) ? storage.get(key) : null;
            } },
            setCloudStatus: (message) => messages.push(message), showToast: (message) => messages.push(message),
            apiJSON: (url, options) => { requests.push({ url, body: options.body }); return new Promise(() => {}); },
        },
    );
    return { sandbox, storage, requests, messages };
}

for (const mode of ['auto', 'push']) {
    for (const corruption of ['json', 'shape', 'categories', 'unavailable']) {
        test('script ' + mode + ' sync blocks ' + corruption + ' storage before making a POST', () => {
            const harness = createCorruptScriptSyncHarness(corruption);
            harness.sandbox.syncScriptBookmarks(mode);
            assert.equal(harness.sandbox.isScriptStorageCorrupt(), true);
            assert.equal(harness.requests.length, 0);
            assert.ok(harness.messages.some((message) => message.includes('损坏')));
            assert.equal(harness.storage.get('revision::alice'), '4');
        });
    }
}

test('an explicit cloud pull never uploads corrupt local script content', () => {
    const harness = createCorruptScriptSyncHarness('json');
    harness.sandbox.syncScriptBookmarks('pull');
    assert.equal(harness.requests.length, 1);
    assert.equal(harness.requests[0].body.mode, 'pull');
    assert.equal(Object.hasOwn(harness.requests[0].body, 'scripts'), false);
    assert.equal(Object.hasOwn(harness.requests[0].body, 'categories'), false);
});

test('valid empty script workspaces are still allowed to upload', () => {
    const harness = createCorruptScriptSyncHarness('none');
    harness.sandbox.syncScriptBookmarks('push');
    assert.equal(harness.requests.length, 1);
    assert.equal(harness.requests[0].body.baseRevision, 4);
    assert.equal(harness.requests[0].body.scripts.length, 0);
});

test('remote path normalization preserves whitespace that distinguishes sibling files', () => {
    const sandbox = loadFunctions(['normalizeSftpDir', 'normalizeRemoteFilePath', 'sanitizeRemoteFileName',
        'joinRemoteFilePath', 'utf8ByteLength'], { TextEncoder });
    assert.equal(sandbox.normalizeSftpDir('/tmp /'), '/tmp ');
    assert.equal(sandbox.normalizeRemoteFilePath('/tmp /report.txt '), '/tmp /report.txt ');
    assert.notEqual(sandbox.normalizeRemoteFilePath('/tmp /report.txt '), sandbox.normalizeRemoteFilePath('/tmp /report.txt'));
    assert.equal(sandbox.sanitizeRemoteFileName(' report.txt '), ' report.txt ');
    assert.equal(sandbox.sanitizeRemoteFileName('   '), '');
    assert.equal(sandbox.joinRemoteFilePath('/tmp ', ' report.txt '), '/tmp / report.txt ');
});

test('SFTP address navigation validates blank input without trimming a valid path', () => {
    const input = { value: '/tmp ' };
    const paths = [];
    const sandbox = loadFunctions(['sftpGo'], {
        document: { getElementById: () => input }, getActiveSession: () => ({}),
        sftpLoad: (remotePath) => paths.push(remotePath),
    });
    sandbox.sftpGo();
    input.value = '   ';
    sandbox.sftpGo();
    assert.deepEqual(paths, ['/tmp ', '/']);
});

function createWhitespaceFileOperationHarness() {
    const elements = new Map();
    const requests = [];
    const renamed = [];
    const refreshed = [];
    const session = { id: 'ssh-session', sshInfo: 'credential', sftpSessionId: 'sftp-session', _connected: true, sftpPath: '/tmp ' };
    function element(id) {
        if (!elements.has(id)) elements.set(id, {
            value: '', textContent: '', classList: { add() {}, remove() {} }, focus() {}, setSelectionRange() {},
        });
        return elements.get(id);
    }
    const sandbox = loadFunctions(
        ['normalizeSftpDir', 'normalizeRemoteFilePath', 'sanitizeRemoteFileName', 'joinRemoteFilePath', 'utf8ByteLength',
            'requestSftpDelete', 'confirmSftpDelete', 'hideSftpDeleteConfirm', 'setSftpDeleteConfirmBusy',
            'requestSftpRename', 'confirmSftpRename', 'hideSftpRenameConfirm', 'setSftpRenameConfirmBusy'],
        {
            sessions: [session], remoteEditors: [], sftpDeleteConfirmRequest: null, sftpRenameConfirmRequest: null,
            AbortController, TextEncoder, setTimeout: (callback) => callback(),
            document: { getElementById: element }, getActiveSession: () => session, getSessionById: () => session,
            remoteEditorsForPath: () => [], remoteEditorsAffectedByRename: () => [], showToast() {},
            abortSessionController() {}, invalidateSftpDirectoryCache() {}, requestWasAborted: () => false,
            remoteEditorRequest: (url, body) => { requests.push({ url, body: JSON.parse(JSON.stringify(body)) }); return Promise.resolve({}); },
            updateRemoteEditorsAfterRename: (target, oldPath, newPath) => renamed.push({ oldPath, newPath }),
            pauseSftpUploadsForRename: () => Promise.resolve([]), updateSftpUploadsAfterRename: () => Promise.resolve(), releaseSftpUploadsAfterRename() {},
            sftpLoad: (remotePath) => refreshed.push(remotePath),
        },
    );
    return { sandbox, requests, renamed, refreshed, element };
}

test('SFTP deletion sends the selected whitespace-suffixed path, not its sibling', async () => {
    const harness = createWhitespaceFileOperationHarness();
    harness.sandbox.requestSftpDelete('/tmp /same ');
    assert.equal(harness.element('sftpDeleteConfirmPath').textContent, '/tmp /same ');
    assert.equal(await harness.sandbox.confirmSftpDelete(), true);
    assert.deepEqual(harness.requests[0], { url: '/file/delete', body: { sshInfo: 'credential', path: '/tmp /same ' } });
    assert.deepEqual(harness.refreshed, ['/tmp ']);
});

test('SFTP renaming preserves the exact source path, destination name and editor paths', async () => {
    const harness = createWhitespaceFileOperationHarness();
    harness.sandbox.requestSftpRename('/tmp /same ', false);
    assert.equal(harness.element('sftpRenameInput').value, 'same ');
    harness.element('sftpRenameInput').value = 'new ';
    assert.equal(await harness.sandbox.confirmSftpRename(), true);
    assert.deepEqual(harness.requests[0], {
        url: '/file/rename', body: { sshInfo: 'credential', path: '/tmp /same ', newName: 'new ', sessionId: 'sftp-session' },
    });
    assert.deepEqual(harness.renamed, [{ oldPath: '/tmp /same ', newPath: '/tmp /new ' }]);
    assert.deepEqual(harness.refreshed, ['/tmp ']);
});

test('confirming an unchanged whitespace-suffixed filename does not rename it to a trimmed sibling', async () => {
    const harness = createWhitespaceFileOperationHarness();
    harness.sandbox.requestSftpRename('/tmp /same ', false);
    assert.equal(await harness.sandbox.confirmSftpRename(), false);
    assert.equal(harness.requests.length, 0);
});

test('RDP clipboard callbacks from an invalidated attempt cannot read or write the local clipboard', () => {
    const session = { _connectGeneration: 1, _closing: false };
    const callbacks = {};
    const accesses = [];
    const sandbox = loadFunctions(['rdpConnectionIsCurrent', 'attachRdpClipboard'], {
        sessions: [session], extractRdpClipboardText: (value) => value, rdpClipboardApiAvailable: () => true,
        setRdpClipboardPending() {}, pushLocalClipboardToRdp: () => accesses.push('read'),
        navigator: { clipboard: { writeText: () => { accesses.push('write'); return Promise.resolve(); } } },
    }, rdpSource);
    sandbox.attachRdpClipboard(session, {
        remoteClipboardChangedCallback: (callback) => { callbacks.changed = callback; },
        forceClipboardUpdateCallback: (callback) => { callbacks.force = callback; },
    }, {}, 1);
    session._connectGeneration++;
    callbacks.changed('stale text');
    callbacks.force();
    assert.deepEqual(accesses, []);
});

test('a shared Cookie switching to another logged-in account cannot prune an unchanged local account scope', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const alice = harness.record('alice-link');
    const bravo = harness.record('bravo-link');
    harness.sandbox.rememberConnectionShare(alice);
    const generation = harness.sandbox.authStateGeneration;
    const listing = harness.sandbox.renderConnectionShareHistory();
    harness.reply(0, { ok: true, data: {
        loggedIn: true, historyScope: 'account:bravo', items: [harness.serverRecord(bravo)],
    } });
    await listing;
    assert.equal(harness.sandbox.currentAccount.username, 'alice');
    assert.equal(harness.sandbox.authStateGeneration, generation);
    assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, alice.link);
    assert.equal(harness.sandbox.readConnectionShareHistory('account:bravo').length, 0);
    assert.doesNotMatch(harness.element('connectionShareHistoryList').innerHTML, /bravo-link/);
    assert.equal(harness.state.accountRefreshes, 1);
});

test('share creation follows the server Cookie owner while the local account and generation remain stale', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const alice = harness.record('alice-link');
    harness.sandbox.rememberConnectionShare(alice);
    const generation = harness.sandbox.authStateGeneration;
    const generating = harness.sandbox.generateConnectionShareLink();
    await flushPromises();
    harness.reply(0, { ok: true, data: {
        id: 'bravo-created', token: 'bravo-token', historyScope: 'account:bravo',
        expiresAt: Math.floor(Date.now() / 1000) + 3600,
    } });
    await generating;
    assert.equal(harness.sandbox.currentAccount.username, 'alice');
    assert.equal(harness.sandbox.authStateGeneration, generation);
    assert.equal(harness.sandbox.readConnectionShareHistory().length, 1);
    assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, alice.link);
    assert.match(harness.sandbox.readConnectionShareHistory('account:bravo')[0].link, /bravo-token#k=key$/);
    assert.equal(harness.element('connectionShareUrl').value, '');
    assert.equal(harness.state.accountRefreshes, 1);
});

test('an explicit server history scope is validated instead of silently using the local fallback', () => {
    const harness = createShareHistoryHarness();
    for (const historyScope of [null, '', 123, 'account:', 'account:alice bravo', 'unknown']) {
        assert.throws(() => harness.sandbox.connectionShareResponseScope({ historyScope }, 'account:alice'));
    }
    assert.equal(harness.sandbox.connectionShareResponseScope({ historyScope: 'account:bravo' }, 'account:alice'), 'account:bravo');
    assert.equal(harness.sandbox.connectionShareResponseScope({ historyScope: 'guest' }, 'account:alice'), 'guest');
    assert.equal(harness.sandbox.connectionShareResponseScope({}, 'account:alice'), 'account:alice');
});

test('a matching server history scope can prune only its own known missing links', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    harness.sandbox.rememberConnectionShare(harness.record('alice-burned'));
    harness.sandbox.rememberConnectionShare(harness.record('bravo-kept'), 'account:bravo');
    const listing = harness.sandbox.renderConnectionShareHistory();
    harness.reply(0, { ok: true, data: { loggedIn: true, historyScope: 'account:alice', items: [] } });
    await listing;
    assert.equal(harness.sandbox.readConnectionShareHistory().length, 0);
    assert.equal(harness.sandbox.readConnectionShareHistory('account:bravo')[0].id, 'bravo-kept');
});

for (const status of [200, 404]) {
    test('share DELETE ' + status + ' from a changed Cookie owner cannot discard the stale local account key', async () => {
        const harness = createShareHistoryHarness();
        harness.account('alice');
        const alice = harness.record('alice-still-valid');
        harness.sandbox.rememberConnectionShare(alice);
        const generation = harness.sandbox.authStateGeneration;
        const deleting = harness.sandbox.deleteConnectionShare(alice.id, alice.token);
        harness.reply(0, { ok: status === 200, data: { historyScope: 'account:bravo' } }, status);
        await deleting;
        assert.equal(harness.sandbox.currentAccount.username, 'alice');
        assert.equal(harness.sandbox.authStateGeneration, generation);
        assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, alice.link);
        assert.equal(harness.state.accountRefreshes, 1);
        assert.equal(harness.requests.length, 1);
        assert.equal(harness.messages.some((message) => message.includes('已删除')), false);
    });
}

test('share DELETE 404 clears a local key only when the server confirms the initiating scope', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const alice = harness.record('alice-gone');
    harness.sandbox.rememberConnectionShare(alice);
    harness.sandbox.rememberConnectionShare(harness.record('bravo-kept'), 'account:bravo');
    harness.sandbox.renderConnectionShareHistory = () => {};
    const deleting = harness.sandbox.deleteConnectionShare(alice.id, alice.token);
    harness.reply(0, { ok: false, data: { historyScope: 'account:alice' } }, 404);
    await deleting;
    assert.equal(harness.sandbox.readConnectionShareHistory().length, 0);
    assert.equal(harness.sandbox.readConnectionShareHistory('account:bravo')[0].id, 'bravo-kept');
    assert.equal(harness.state.accountRefreshes, 0);
});

test('share DELETE 404 without authoritative ownership does not erase the local key', async () => {
    const harness = createShareHistoryHarness();
    harness.account('alice');
    const alice = harness.record('alice-unverified');
    harness.sandbox.rememberConnectionShare(alice);
    const deleting = harness.sandbox.deleteConnectionShare(alice.id, alice.token);
    harness.reply(0, { ok: false }, 404);
    await deleting;
    assert.equal(harness.sandbox.readConnectionShareHistory()[0].link, alice.link);
    assert.equal(harness.state.accountRefreshes, 1);
});

test('quiet reconnect strips repeated Debian MOTD and Last login while preserving prompt and modes', () => {
    const sandbox = loadFunctions(
        ['stripTerminalAnsi', 'looksLikeShellPrompt', 'hasLoginBannerMarkers', 'extractQuietReconnectOutput', 'formatQuietReconnectOutput'],
        {},
    );
    const debianBanner = [
        'Linux localhost 6.12.117+deb13-arm64 #1 SMP Debian 6.12.117-1 (2026-11-12) aarch64',
        '',
        'The programs included with the Debian GNU/Linux system are free software;',
        'the exact distribution terms for each program are described in the',
        'individual files in /usr/share/doc/*/copyright.',
        '',
        'Debian GNU/Linux comes with ABSOLUTELY NO WARRANTY, to the extent',
        'permitted by applicable law.',
        'Last login: Fri Dec 18 09:03:28 2026 from 138.2.13.40',
        '\x1b[?2004hroot@localhost:~# ',
    ].join('\r\n');

    const extracted = sandbox.extractQuietReconnectOutput(debianBanner);
    assert.equal(extracted.filtered, true);
    assert.equal(extracted.hasPrompt, true);
    assert.equal(extracted.output, '\x1b[?2004hroot@localhost:~# ');

    // Same prompt on current terminal line is redrawn cleanly in place without adding blank lines.
    const samePromptSession = {
        term: {
            buffer: {
                active: {
                    cursorX: 18,
                    baseY: 0,
                    cursorY: 0,
                    getLine: () => ({ translateToString: () => 'root@localhost:~#' }),
                },
            },
        },
    };
    assert.equal(
        sandbox.formatQuietReconnectOutput(samePromptSession, extracted.output),
        '\r\x1b[2K\x1b[?2004hroot@localhost:~# ',
    );

    // Different text on current line gets a clean newline before the prompt.
    const busyLineSession = {
        term: {
            buffer: {
                active: {
                    cursorX: 4,
                    baseY: 0,
                    cursorY: 0,
                    getLine: () => ({ translateToString: () => 'done' }),
                },
            },
        },
    };
    assert.equal(
        sandbox.formatQuietReconnectOutput(busyLineSession, extracted.output),
        '\r\n\x1b[?2004hroot@localhost:~# ',
    );

    // Alternate-screen TUI sessions (e.g. tmux) must pass through completely untouched.
    const tui = '\x1b[?1049hWelcome to tmux\r\nLast login: now\r\n';
    const tuiResult = sandbox.extractQuietReconnectOutput(tui);
    assert.equal(tuiResult.filtered, false);
    assert.equal(tuiResult.output, tui);
});

test('heartbeat ignores throttled background intervals and only closes after consecutive unanswered pings', () => {
    const timers = new Map();
    let nextTimer = 0;
    let closed = 0;
    const sent = [];
    const ws = {
        readyState: 1,
        send: (msg) => sent.push(msg),
        close: () => { closed++; },
    };
    const session = { hostname: 'oci-host', ws, _connected: true, _connectGeneration: 1 };
    const sandbox = loadFunctions(['sendSessionHeartbeatPing'], {
        SSH_HEARTBEAT_PONG_TIMEOUT_MS: 12000,
        SSH_HEARTBEAT_MAX_MISSED: 2,
        document: { hidden: false },
        showToast: () => {},
        setTimeout: (fn) => { timers.set(++nextTimer, fn); return nextTimer; },
        clearTimeout: (id) => { timers.delete(id); },
        Date,
    });

    // First ping sent; simulate normal pong arriving before timeout — even if the
    // next ping does not run for 60s+, no false disconnect can occur.
    assert.equal(sandbox.sendSessionHeartbeatPing(session, ws, () => true), true);
    assert.deepEqual(sent, ['ping']);
    session._pingPending = false;
    session._heartbeatMissed = 0;
    for (const [, fn] of timers) fn();
    timers.clear();
    assert.equal(closed, 0);

    // Now simulate genuinely dead socket: 1st timeout triggers a follow-up probe,
    // and only the 2nd consecutive unanswered timeout closes the socket.
    assert.equal(sandbox.sendSessionHeartbeatPing(session, ws, () => true), true);
    assert.equal(sent.length, 2);
    const firstTimeout = [...timers.values()][0];
    timers.clear();
    firstTimeout();
    assert.equal(closed, 0);
    assert.equal(sent.length, 3);
    const secondTimeout = [...timers.values()][0];
    timers.clear();
    secondTimeout();
    assert.equal(closed, 1);
});

test('hidden tab defers auto-reconnect until visible instead of looping in the background', () => {
    const sockets = [];
    let scheduled = 0;
    const session = {
        hostname: 'oci-host',
        sshInfo: 'info',
        term: { cols: 80, rows: 24, write() {}, scrollToBottom() {}, focus() {} },
    };
    const sandbox = loadFunctions(
        ['connectSession', 'parseTerminalControlMessage', 'clearSessionHeartbeatTimers', 'clearTerminalInputQueue', 'clearTermWriteQueue', 'flushTermWriteQueue', 'isNonRetryableDiagnosisCode'],
        {
            sessions: [session],
            activeIdx: 0,
            serverInfoModalIdx: -1,
            TERMINAL_CONTROL_PREFIX: '__WEBSSH_CONTROL__:',
            SSH_HEARTBEAT_INTERVAL_MS: 15000,
            document: { hidden: true, getElementById: () => null },
            WebSocket: function () { this.readyState = 1; this.send = () => {}; this.close = () => {}; sockets.push(this); },
            buildTerminalWebSocketURL: () => 'ws://same-origin/term',
            stopTopbarMetricsPolling() {},
            startTopbarMetricsPolling() {},
            stopServerInfoNetStream() {},
            cancelSessionSftpRequests() {},
            handleRemoteEditorsSessionConnected() {},
            handleRemoteEditorsSessionDisconnected() {},
            scheduleSftpWarmup() {},
            syncTermSize() {},
            maybeShowFirstServerInfoGuide() {},
            updateSSHAuthRetryModalForActive() {},
            updateHostKeyMismatchModalForActive() {},
            hideLoginDiagnosis() {},
            showLoginDiagnosis() {},
            cancelSessionAutoReconnect() {},
            scheduleSessionAutoReconnect() { scheduled++; },
            renderTabs() {},
            renderTermConnBanner() {},
            showToast() {},
            addEventListener() {},
            setTimeout: () => 1,
            clearTimeout() {},
            setInterval: () => 1,
            clearInterval() {},
            Date,
        },
    );

    sandbox.connectSession(session);
    sockets[0].onmessage({ data: '__WEBSSH_CONTROL__:' + JSON.stringify({ type: 'connection-ready' }) });
    assert.equal(session._connected, true);

    sockets[0].onclose();
    assert.equal(session._connected, false);
    assert.equal(session._connectionState, 'disconnected');
    assert.equal(session._pendingReconnectOnVisible, true);
    assert.equal(scheduled, 0);
    assert.equal(sockets.length, 1);
});

test('retryable timeout during auto-reconnect keeps retrying without dumping raw red error to terminal', () => {
    const sockets = [];
    const termWrites = [];
    let scheduled = 0;
    const session = {
        hostname: '132.145.125.68',
        sshInfo: 'info',
        _hasConnectedOnce: true,
        _autoReconnectAttempts: 1,
        _quietReconnect: true,
        term: { cols: 80, rows: 24, write: (d) => termWrites.push(d), scrollToBottom() {}, focus() {} },
    };
    const sandbox = loadFunctions(
        ['connectSession', 'parseTerminalControlMessage', 'clearSessionHeartbeatTimers', 'clearTerminalInputQueue', 'clearTermWriteQueue', 'flushTermWriteQueue', 'isNonRetryableDiagnosisCode', 'isPasswordAuthFailure', 'isSSHPreConnectFailure', 'stripAnsiText'],
        {
            sessions: [session],
            activeIdx: 0,
            TERMINAL_CONTROL_PREFIX: '__WEBSSH_CONTROL__:',
            document: { hidden: false, getElementById: () => null },
            WebSocket: function () { this.readyState = 1; this.send = () => {}; this.close = () => {}; sockets.push(this); },
            buildTerminalWebSocketURL: () => 'ws://same-origin/term',
            stopTopbarMetricsPolling() {},
            stopServerInfoNetStream() {},
            cancelSessionSftpRequests() {},
            handleRemoteEditorsSessionDisconnected() {},
            cancelSessionAutoReconnect() {},
            scheduleSessionAutoReconnect() { scheduled++; },
            showSshDisconnected() { termWrites.push('DISCONNECTED_NOTICE'); },
            showLoginDiagnosis() {},
            renderTabs() {},
            renderTermConnBanner() {},
            showToast() {},
            addEventListener() {},
            setTimeout: () => 1,
            clearTimeout() {},
            clearInterval() {},
            Date,
        },
    );

    sandbox.connectSession(session);
    sockets[0].onmessage({
        data: '__WEBSSH_CONTROL__:' + JSON.stringify({
            type: 'connection-diagnosis',
            code: 'timeout',
            title: '连接超时（服务器无响应）',
            hint: 'hint',
            message: 'failed to connect: dial tcp 132.145.125.68:22: i/o timeout',
        }),
    });
    sockets[0].onmessage({ data: '\x1b[31mfailed to connect: dial tcp 132.145.125.68:22: i/o timeout\x1b[0m' });
    sockets[0].onclose();

    assert.equal(scheduled, 1);
    assert.deepEqual(termWrites, []);
});

test('privacy mask reflects real connection state and unlocks directly into quiet reconnect when offline', () => {
    const mask = { hidden: true };
    const sub = { textContent: '' };
    const btn = { textContent: '' };
    const tv = { classList: { contains: (c) => c === 'active' } };
    const elements = { privacyBlurMask: mask, privacyBlurSub: sub, privacyBlurBtn: btn, terminalView: tv };
    const reconnectCalls = [];
    let focused = 0;
    const session = { kind: 'ssh', _connected: false, _connectionState: 'disconnected', term: { focus: () => { focused++; } } };
    const sandbox = loadFunctions(['updatePrivacyMaskUI', 'lockPrivacyMask', 'unlockPrivacyMask'], {
        document: { getElementById: (id) => elements[id] || null },
        getActiveSession: () => session,
        reconnectSshSession: (s, opts) => { reconnectCalls.push({ s, opts }); },
    });

    sandbox.lockPrivacyMask();
    assert.equal(mask.hidden, false);
    assert.match(sub.textContent, /已断开/);
    assert.equal(btn.textContent, '解锁并重连');

    sandbox.unlockPrivacyMask();
    assert.equal(mask.hidden, true);
    assert.equal(reconnectCalls.length, 1);
    assert.equal(reconnectCalls[0].opts.quiet, true);
    assert.equal(focused, 1);

    session._connected = true;
    session._connectionState = 'connected';
    sandbox.lockPrivacyMask();
    assert.match(sub.textContent, /保持连接/);
    assert.equal(btn.textContent, '立即解锁');
});

test('frontend error diagnosis surfaces self-host block and fail-closed outbound proxy guidance', () => {
    const sandbox = loadFunctions(['diagnoseClientConnectionError', 'isNonRetryableDiagnosisCode'], {});

    const selfDiag = sandbox.diagnoseClientConnectionError('failed to connect: blocked self/host target: 127.0.0.1');
    assert.match(selfDiag.title, /禁止连接 WebSSH 本机地址/);
    assert.equal(sandbox.isNonRetryableDiagnosisCode('egress_self_blocked'), true);

    const reqDiag = sandbox.diagnoseClientConnectionError('failed to connect: outbound proxy required');
    assert.match(reqDiag.title, /强制出口代理未配置/);
    assert.equal(sandbox.isNonRetryableDiagnosisCode('outbound_proxy_required'), true);

    const unavailDiag = sandbox.diagnoseClientConnectionError('failed to connect: outbound proxy unavailable: connection refused');
    assert.match(unavailDiag.title, /出口代理不可用/);

    assert.match(composeSource, /WEBSSH_SELF_HOSTS=/);
    assert.match(composeSource, /WEBSSH_OUTBOUND_PROXY=/);
    assert.match(composeSource, /WEBSSH_REQUIRE_OUTBOUND_PROXY=/);
    const warpCompose = fs.readFileSync(path.join(__dirname, '..', 'docker-compose.warp.yml'), 'utf8');
    assert.match(warpCompose, /WEBSSH_OUTBOUND_PROXY=socks5:\/\/warp:1080/);
    assert.match(warpCompose, /WEBSSH_REQUIRE_OUTBOUND_PROXY=true/);

    const egressScript = fs.readFileSync(path.join(__dirname, '..', 'egress.sh'), 'utf8');
    assert.match(egressScript, /cf\|warp\|cloudflare\)/);
    assert.match(egressScript, /local\|direct\|host\)/);
    assert.match(egressScript, /\/usr\/local\/bin\/webssh-egress/);
    assert.match(setupSource, /EGRESS_MODE_VALUE="cf"/);
    assert.match(setupSource, /install_egress_cli/);
    assert.match(updateScriptSource, /docker-compose\.warp\.yml/);
});

test('three-platform UI tokens, syntax integrity, mobile toolbar, and popover mutual exclusion', () => {
    // --txt and --txt-dim tokens must be defined for RDP / login / modal readability in all themes
    assert.match(styleSource, /--txt:\s*var\(--t1\)/);
    assert.match(styleSource, /--txt-dim:\s*var\(--t2\)/);

    // No corrupted transition fragments like ", border-color var(--tr)}" outside transition rules
    const corruptedLines = styleSource
        .split('\n')
        .filter((line) => /,\s*(border-color|color|opacity|transform)\s+(var\(--tr\)|\.18s)\}\r?$/.test(line) && !/transition:/.test(line));
    assert.equal(corruptedLines.length, 0);

    // Paste Guard / Danger Guard modal header & close button styles + Zen mode topbar hiding
    assert.match(styleSource, /\.modal-hd\s*\{/);
    assert.match(styleSource, /\.modal-close\s*\{/);
    assert.match(styleSource, /body\.zen-mode\s+\.term-topbar/);

    // WARP dropdown topbar overflow exemption and single-row flex mobile toolbar
    assert.match(styleSource, /\.term-topbar:has\(#warpEgressMenu\.open\)/);
    assert.match(styleSource, /@media \(max-width: 520px\)[\s\S]*\.topbar-right\s*\{[^}]*display:\s*flex/);

    // Mutual exclusion between WARP menu, Connection Settings menu, SFTP, and Script Drawer
    assert.match(shareSource, /function toggleConnectionSettingsMenu[\s\S]*closeWarpEgressMenu/);
    assert.match(shareSource, /function openConnectionShareModal[\s\S]*closeWarpEgressMenu/);
    assert.match(appSource, /function toggleScriptDrawer[\s\S]*closeWarpEgressMenu/);
    assert.match(appSource, /function toggleSftp[\s\S]*closeWarpEgressMenu/);
});

test('v0.7.9 visual, security, and functional hardening invariants', () => {
    // 1. SSH/RDP protocol tab uses pixel-snapped 1px solid border (no inset box-shadow zoom seam)
    const protoTail = styleSource.slice(styleSource.lastIndexOf('.proto-tab.active'));
    assert.match(protoTail, /border-color:\s*rgba\(2,\s*132,\s*199/);
    assert.match(styleSource, /\.proto-tab\s*\{\s*border:\s*1px solid transparent;\s*background-clip:\s*padding-box;/);

    // 2. Admin & mobile Server Info modals stack above topbar (z-index > 900)
    assert.match(styleSource, /\.account-admin-overlay\{z-index:1120\}/);
    assert.match(styleSource, /\.account-edit-overlay\{z-index:1220\}/);
    assert.match(styleSource, /\.server-info-overlay\s*\{\s*z-index:\s*1050;/);

    // 3. RDP overlay text stays readable in light mode; auto-light theme styles tabs & cmd-input
    assert.match(styleSource, /\.rdp-overlay-text\s*\{\s*color:\s*#e8e8f0;/);
    assert.match(styleSource, /@media \(prefers-color-scheme: light\)[\s\S]*html:not\(\[data-theme\]\) \.ssh-tab/);
    assert.match(styleSource, /\.toast\.warn,\s*\.toast\.warning/);

    // 4. Terminal background presets are not silently treated as default colors
    const bgDefaultFn = extractFunction('isDefaultTermBg');
    assert.equal(bgDefaultFn.includes('#282a36'), false);
    assert.equal(bgDefaultFn.includes('#002b36'), false);

    // 5. Multiline paste goes directly to pasteTextToSshSession without a confirmation modal
    assert.doesNotMatch(appSource, /openPasteGuardModal/);
    assert.doesNotMatch(indexSource, /id="pasteGuardModal"/);
    assert.match(extractFunction('termPaste'), /pasteTextToSshSession\(targetSession, text\)/);

    // 6. SFTP keyboard nav never hijacks editable controls, remote editor, or modals
    const sftpKbFn = extractFunction('handleSftpKeyboardNav');
    assert.match(sftpKbFn, /tag === 'INPUT' \|\| tag === 'TEXTAREA' \|\| tag === 'SELECT'/);
    assert.match(sftpKbFn, /\.remote-editor-window/);

    // 7. Capture Ctrl+W / Ctrl+R stops propagation so xterm does not double-send control bytes
    assert.match(appSource, /if \(key === 'w'\) \{\s*event\.preventDefault\(\);\s*event\.stopPropagation\(\);/);
    assert.match(appSource, /else if \(key === 'r'\) \{\s*event\.preventDefault\(\);\s*event\.stopPropagation\(\);/);

    // 8. Stale ws.onclose returns before mutating replacement session's banner filter or write queue
    assert.match(appSource, /ws\.onclose = function \(\) \{\s*if \(transportTimer\)[^\n]*\n\s*if \(!isCurrentConnection\(\) \|\| session\.ws !== ws\) return;/);

    // 9. RDP auto-clipboard sync on focus is opt-in (default false) and credentials wiped on close
    assert.match(rdpSource, /autoSyncClipboard:\s*false/);
    assert.match(rdpSource, /session\.password = '';[\s\S]*session\.relay\.privateKey = '';/);

    // 10. Docker & WARP hardening: empty default trusted proxies, warp=(on|plus) healthcheck, safe remote download proxy routing
    assert.match(composeSource, /WEBSSH_TRUSTED_PROXIES=\$\{WEBSSH_TRUSTED_PROXIES:-\}/);
    const warpCompose = fs.readFileSync(path.join(__dirname, '..', 'docker-compose.warp.yml'), 'utf8');
    assert.match(warpCompose, /grep -Eq 'warp=\(on\|plus\)'/);
    const dlSecSource = fs.readFileSync(path.join(__dirname, '..', 'controller', 'download_security.go'), 'utf8');
    assert.match(dlSecSource, /core\.DialValidatedIPsViaOutboundProxy/);
    const warpGoSource = fs.readFileSync(path.join(__dirname, '..', 'controller', 'warp.go'), 'utf8');
    assert.match(warpGoSource, /func isWarpActive\(state string\) bool/);
    const previewGoSource = fs.readFileSync(path.join(__dirname, '..', 'controller', 'preview_stream.go'), 'utf8');
    assert.match(previewGoSource, /grantClient := cloneSFTPClientConfig\(client\)/);
});

test('v0.7.10 external background image CSP and customizable dark overlay persistence', () => {
    const mainGoSource = fs.readFileSync(path.join(__dirname, '..', 'main.go'), 'utf8');
    assert.match(mainGoSource, /img-src 'self' data: blob: https: http:;/);

    assert.match(indexSource, /id="customBgImg"/);
    assert.match(indexSource, /id="toggleBgOverlay"/);
    assert.match(indexSource, /id="bgOverlayRange"/);
    assert.match(indexSource, /id="bgOverlayLabel"/);
    assert.match(indexSource, /var bgOverlayOpacity = parseInt\(s\.bgOverlayOpacity, 10\);[\s\S]*bgOverlayOpacity = 20;[\s\S]*--bg-overlay-opacity/);

    assert.match(styleSource, /#particles\{position:fixed;inset:0;z-index:2;pointer-events:none\}/);
    assert.match(styleSource, /\.custom-bg\{position:fixed;inset:0;z-index:1;/);
    assert.match(styleSource, /\.custom-bg::after\{[^}]*var\(--bg-overlay-opacity,\.2\)/);

    const setBgFn = extractFunction('setBgImage');
    assert.match(setBgFn, /getElementById\('customBgImg'\)/);
    assert.match(setBgFn, /img\.src = safeUrl;/);
    assert.match(extractFunction('sanitizeBgImageUrl'), /parsed\.protocol !== 'http:' && parsed\.protocol !== 'https:'/);
    assert.match(extractFunction('applyBgOverlaySettings'), /--bg-overlay-opacity/);
    assert.match(extractFunction('toggleBgOverlayEffect'), /saveSettings\(s\)/);
    assert.match(extractFunction('changeBgOverlayOpacity'), /saveSettings\(s\)/);
    assert.match(extractFunction('initSettings'), /applyBgOverlaySettings\(s\)/);
    assert.match(extractFunction('renderBgSwatches'), /applyBgOverlaySettings\(s\)/);
    assert.match(extractFunction('resetAllSettings'), /bgOverlayEnabled:\s*true,\s*bgOverlayOpacity:\s*DEFAULT_BG_OVERLAY_OPACITY/);
});

test('v0.7.11 login container does not clip login card shadow into an outer box', () => {
    assert.match(styleSource, /\.login-layout\{[^}]*overflow-y:auto/);
    assert.match(styleSource, /\.login-container\{[^}]*overflow:visible/);
    assert.doesNotMatch(styleSource, /\.login-container\{[^}]*overflow-y:auto/);

    const version = fs.readFileSync(path.join(__dirname, '..', 'VERSION'), 'utf8').trim();
    assert.match(version, /^\d+\.\d+\.\d+$/);
});

test('v0.7.12 SSH terminal supports shared and customizable wallpaper with shared dark overlay', () => {
    assert.match(indexSource, /id="toggleTermBgImage"/);
    assert.match(indexSource, /id="termBgImageUrl"/);
    assert.match(indexSource, /id="termBgImageSaveBtn"/);

    assert.match(styleSource, /body\.terminal-active:not\(\.term-bg-image-active\)\s*\.custom-bg/);
    assert.match(styleSource, /body\.term-bg-image-active:not\(\.active-rdp\)\s*\.term-main/);
    assert.match(styleSource, /body\.term-bg-image-active:not\(\.active-rdp\)\s*\.term-instance\s+\.xterm\s*\{[^}]*background:\s*transparent\s*!important/);

    assert.match(extractFunction('getEffectiveBgImageUrl'), /settings\.termBgImageEnabled === false/);
    assert.match(extractFunction('getEffectiveBgImageUrl'), /sanitizeBgImageUrl\(settings\.termBgImage\) \|\| loginUrl/);
    assert.match(extractFunction('isTerminalWallpaperActive'), /getEffectiveBgImageUrl\(settings,\s*true\)/);
    assert.match(extractFunction('toggleTermBgImageEffect'), /saveSettings\(s\)/);
    assert.match(extractFunction('applyTermBgImage'), /saveSettings\(s\)/);
    assert.match(extractFunction('syncActiveBackgroundView'), /term-bg-image-active/);
    assert.match(extractFunction('setBgImage'), /safeUrl === _currentBgImageUrl/);
    assert.match(extractFunction('buildTerminalTheme'), /isTerminalWallpaperActive\(\)/);
    assert.match(extractFunction('initSettings'), /addEventListener\('webssh:viewchange'/);

    const version = fs.readFileSync(path.join(__dirname, '..', 'VERSION'), 'utf8').trim();
    assert.match(version, /^\d+\.\d+\.\d+$/);
});

test('v0.7.13 active SSH tab redesign and reliable double-click IP copy', () => {
    assert.doesNotMatch(styleSource, /border-color:\s*#facc15/);
    assert.doesNotMatch(styleSource, /border-color:\s*#9a6700/);
    assert.match(styleSource, /\.ssh-tab\s*\{[^}]*user-select:\s*none/);

    const handleFn = extractFunction('handleTabClick');
    assert.match(handleFn, /copyIP\(formatHostForInput\(sess\.hostname\)\)/);
    assert.match(handleFn, /switchTab\(idx,\s*true\)/);
    assert.match(extractFunction('renderTabs'), /onclick="handleTabClick\(event,/);
    assert.match(extractFunction('copyIP'), /'已复制 IP: ' \+ host/);

    const version = fs.readFileSync(path.join(__dirname, '..', 'VERSION'), 'utf8').trim();
    assert.match(version, /^\d+\.\d+\.\d+$/);
});

test('v0.7.14 SSH terminal chrome polish, transparent selection over wallpaper, in-menu bg switcher, and auto-trim credentials', () => {
    assert.match(indexSource, /id="termBgModeWallpaperBtn"/);
    assert.match(indexSource, /id="termBgModeSolidBtn"/);
    assert.match(indexSource, /id="termMenuBgOverlayRange"/);
    assert.match(indexSource, /id="termMenuBgOverlayLabel"/);

    assert.match(styleSource, /\.custom-bg::after\{[^}]*var\(--bg-overlay-color,#000\)/);
    assert.match(styleSource, /\.term-body \.xterm\.focus \.xterm-selection div\s*\{[^}]*background-color:\s*rgba\(56,\s*189,\s*248,\s*0\.30\)\s*!important/);
    assert.doesNotMatch(styleSource, /\.ssh-tab\.active::after/);
    assert.match(styleSource, /\.cmd-send\s*\{[^}]*background:\s*rgba\(255,\s*255,\s*255,\s*0\.09\)\s*!important/);

    assert.match(extractFunction('setTermBgImageEnabled'), /saveSettings\(s\)/);
    assert.match(extractFunction('syncBgOverlayTint'), /--bg-overlay-color/);
    assert.match(extractFunction('trimCredentialValue'), /\.trim\(\)/);
    assert.match(appSource, /CREDENTIAL_TRIM_INPUT_IDS = \[[\s\S]*'password'[\s\S]*'newTabPass'[\s\S]*'retryPass'[\s\S]*'rdpRetryPass'[\s\S]*'connBookmarkPassword'/);
    assert.match(extractFunction('installCredentialTrimListeners'), /CREDENTIAL_TRIM_INPUT_IDS\.forEach/);
    assert.match(extractFunction('buildSSHInfoFromForm'), /trimCredentialValue\(pwEl\.value\)/);
    assert.match(extractFunction('addNewTab'), /trimCredentialValue\(pwEl\.value\)/);
    assert.match(extractFunction('submitSSHAuthRetry'), /trimCredentialValue\(passEl\.value\)/);
    assert.match(extractFunction('saveConnBookmarkEditor'), /trimCredentialValue\(passwordEl\.value\)/);
    assert.match(rdpSource, /trimCredentialValue\(passwordEl\.value\)/);
    assert.match(rdpSource, /trimCredentialValue\(passEl\.value\)/);

    const version = fs.readFileSync(path.join(__dirname, '..', 'VERSION'), 'utf8').trim();
    assert.match(version, /^\d+\.\d+\.\d+$/);
});

test('v0.7.15 dark-mode terminal chrome overrides legacy flat-black specificity so active SSH tab stands out clearly', () => {
    assert.match(styleSource, /html\[data-theme="dark"\]\s+\.ssh-tab\.active,\s*html:not\(\[data-theme\]\)\s+\.ssh-tab\.active\s*\{[^}]*background:\s*rgba\(255,\s*255,\s*255,\s*0\.16\)\s*!important/);
    assert.match(styleSource, /html\[data-theme="dark"\]\s+\.tab-add-btn,\s*html:not\(\[data-theme\]\)\s+\.tab-add-btn\s*\{[^}]*background:\s*transparent\s*!important/);
    assert.match(styleSource, /html\[data-theme="dark"\]\s+\.term-topbar\.glass-bar/);

    const version = fs.readFileSync(path.join(__dirname, '..', 'VERSION'), 'utf8').trim();
    assert.equal(version, '0.7.15');
});
