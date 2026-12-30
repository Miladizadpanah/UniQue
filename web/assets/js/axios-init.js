axios.defaults.headers.post['Content-Type'] = 'application/x-www-form-urlencoded; charset=UTF-8';
axios.defaults.headers.common['X-Requested-With'] = 'XMLHttpRequest';
// Global safety net: with no default timeout, one wedged endpoint (panel
// mid-restart, a half-upgraded binary, a locked DB) pinned EVERY page's
// await forever — spinners that never cleared, modals stuck on Saving.
// 30s bounds the worst case panel-wide; callers that pass an explicit
// timeout (the tunnels page's 15-20s) still win.
axios.defaults.timeout = 30000;

axios.interceptors.request.use(
    (config) => {
        if (config.data instanceof FormData) {
            config.headers['Content-Type'] = 'multipart/form-data';
        } else {
            config.data = Qs.stringify(config.data, {
                arrayFormat: 'repeat',
            });
        }
        return config;
    },
    (error) => Promise.reject(error),
);

let last401Reload = 0;
axios.interceptors.response.use(
    (response) => response,
    (error) => {
        if (error.response && error.response.status === 401) {
            // Session expired: reload into the login page — at most once
            // per 10s. Reloading on EVERY 401 turned any endpoint that
            // legitimately answers 401 (a permission edge, a race with
            // logout mid-refresh) into an endless reload loop: spinner
            // forever, every button dead, no error ever painted. The
            // rejection still propagates, so callers settle with a real
            // error message instead of a promise resolving to undefined.
            const now = Date.now();
            if (now - last401Reload > 10000) {
                last401Reload = now;
                window.location.reload();
            }
        }
        return Promise.reject(error);
    }
);
