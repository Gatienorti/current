(() => {
    const control = document.getElementById('current-theme');
    if (!control) return;
    const preference = 'current-theme';
    const system = matchMedia('(prefers-color-scheme: dark)');
    try {
        const stored = localStorage.getItem(preference);
        if ([...control.options].some(option => option.value === stored)) control.value = stored;
    } catch {}
    function setTheme() {
        const chosen = control.value;
        document.documentElement.dataset.theme = chosen === 'system' ? (system.matches ? 'dark' : 'light') : chosen;
    }
    control.addEventListener('change', () => {
        try { localStorage.setItem(preference, control.value); } catch {}
        setTheme();
    });
    system.addEventListener('change', setTheme);
    setTheme();
})();

(() => {
    const content = document.querySelector('#current-live');
    const control = document.querySelector('#current-refresh');
    if (!content || !control) return;

    const preference = 'current-refresh-seconds';
    let timer;
    let pending = false;
    let done = false;
    let previous = content.innerHTML;
    try {
        const stored = localStorage.getItem(preference);
        if ([...control.options].some(option => option.value === stored)) control.value = stored;
    } catch {
        // The default interval also works with storage disabled.
    }

    function schedule() {
        clearTimeout(timer);
        if (!document.hidden && !pending && !done && Number(control.value) > 0) {
            timer = setTimeout(refresh, Number(control.value) * 1000);
        }
    }

    async function refresh() {
        if (document.hidden || content.contains(document.activeElement) || pending) return schedule();
        pending = true;
        try {
            const response = await fetch(location.href, { cache: 'no-store', signal: AbortSignal.timeout(3000) });
            if (!response.ok || document.hidden || Number(control.value) === 0) return;
            const next = new DOMParser().parseFromString(await response.text(), 'text/html').querySelector('#current-live');
            if (!next || content.contains(document.activeElement)) return;
            if (next.innerHTML !== previous) {
                previous = next.innerHTML;
                const selected = next.querySelector('[data-selected-attempt]')?.id;
                const previousSelected = content.querySelector('[data-selected-attempt]')?.id;
                const open = new Map([...content.querySelectorAll('details[id]')].map(el => [el.id, el.open]));
                if (selected !== previousSelected) {
                    open.delete(selected);
                    open.delete(previousSelected);
                }
                for (const detail of next.querySelectorAll('details[id]')) {
                    if (open.has(detail.id)) detail.open = open.get(detail.id);
                }
                content.replaceChildren(...next.childNodes);
                content.dispatchEvent(new Event('current:refreshed', {bubbles: true}));
            }
            done = next.hasAttribute('data-refresh-done');
            if (done) control.closest('label').remove();
        } catch {
            // A failed refresh leaves the most recent rendered snapshot visible.
        } finally {
            pending = false;
            schedule();
        }
    }

    control.addEventListener('change', () => {
        try { localStorage.setItem(preference, control.value); } catch {}
        schedule();
    });
    document.addEventListener('visibilitychange', schedule);
    schedule();
})();

(() => {
    function initialize(root) {
        for (const map of root.querySelectorAll('.execution-map')) {
            const view = map.querySelector('.map-window');
            const nodes = map.querySelector('.job-map');
            const controls = map.querySelector('.map-controls');
            let scale = 1;
            controls.hidden = false;

            function zoom(next) {
                const center = (view.scrollLeft + view.clientWidth / 2) / scale;
                scale = Math.max(.3, Math.min(1.65, next));
                nodes.style.zoom = scale;
                view.scrollLeft = center * scale - view.clientWidth / 2;
            }

            controls.addEventListener('click', event => {
                const action = event.target.closest('button')?.dataset.zoom;
                if (action === 'in') zoom(scale * 1.2);
                if (action === 'out') zoom(scale / 1.2);
                if (action === 'fit') {
                    zoom(Math.min(1, view.clientWidth / nodes.offsetWidth));
                    view.scrollLeft = 0;
                }
            });

            let drag;
            view.addEventListener('pointerdown', event => {
                if (event.pointerType === 'touch' || event.button !== 0 || event.target.closest('a')) return;
                drag = {id: event.pointerId, start: event.clientX, left: view.scrollLeft};
                view.setPointerCapture(event.pointerId);
            });
            view.addEventListener('pointermove', event => {
                if (drag?.id === event.pointerId) view.scrollLeft = drag.left + drag.start - event.clientX;
            });
            view.addEventListener('lostpointercapture', () => { drag = undefined; });
        }

        for (const button of root.querySelectorAll('[data-copy-prompt]')) {
            button.addEventListener('click', async () => {
                const section = button.closest('.debug-prompt');
                const prompt = section.querySelector('textarea');
                const status = section.querySelector('[data-copy-status]');
                try {
                    await navigator.clipboard.writeText(prompt.value);
                    status.textContent = 'Copied';
                } catch {
                    prompt.focus();
                    prompt.select();
                    status.textContent = 'Copy the selected text';
                }
            });
        }
    }
    initialize(document);
    document.addEventListener('current:refreshed', event => initialize(event.target));
    document.addEventListener('click', event => {
        const link = event.target.closest('a[href^="#attempt-"]');
        if (!link) return;
        const step = document.getElementById(link.hash.slice(1));
        if (!step?.classList.contains('step-detail')) return;
        event.preventDefault();
        const attempt = step.closest('.attempt');
        if (attempt) attempt.open = true;
        step.open = true;
        history.replaceState(null, '', link.hash);
        step.scrollIntoView({block: 'center', behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'instant' : 'smooth'});
        step.querySelector('summary').focus({preventScroll: true});
    });

})();

function initializeTimelines(root) {
    for (const timeline of root.querySelectorAll('.timeline')) {
        const label = timeline.querySelector('[data-timeline-mode]');
        const scale = label.querySelector('select');
        const rows = [...timeline.querySelectorAll('[data-start]')].map(row => {
            const end = Number(row.dataset.end);
            const start = Number(row.dataset.start) || end;
            return { start: Math.min(start, end), end, bar: row.querySelector('.timeline-bar') };
        });
        const first = Math.min(...rows.map(row => row.start));
        const last = Math.max(...rows.map(row => row.end));
        const longest = Math.max(1, ...rows.map(row => row.end - row.start));
        function draw() {
            const actual = scale.value === 'clock';
            const span = actual ? Math.max(1, last - first) : longest;
            for (const row of rows) {
                row.bar.style.setProperty('--offset', Math.min(99, actual ? 100 * (row.start - first) / span : 0) + '%');
                row.bar.style.setProperty('--duration', 100 * (row.end - row.start) / span + '%');
            }
        }
        label.hidden = false;
        scale.addEventListener('change', draw);
        timeline.addEventListener('click', event => {
            const target = event.target.closest('a[href^="#attempt-"]');
            if (!target) return;
            const details = document.getElementById(target.hash.slice(1));
            if (details) details.open = true;
        });
        draw();
    }
}
initializeTimelines(document);
document.addEventListener('current:refreshed', event => initializeTimelines(event.target));
