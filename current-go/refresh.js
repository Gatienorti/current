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

(() => {
    const picker = document.querySelector('[data-date-range]');
    if (!picker || typeof HTMLDialogElement === 'undefined' || typeof HTMLDialogElement.prototype.showModal !== 'function') return;
    const form = picker.closest('form');
    const dialog = picker.querySelector('dialog');
    const trigger = picker.querySelector('[data-range-open]');
    const grid = dialog.querySelector('.calendar-days');
    const monthLabel = dialog.querySelector('[data-month-label]');
    const preview = dialog.querySelector('[data-range-preview]');
    const apply = dialog.querySelector('[data-range-apply]');
    const windowInput = form.elements.window;
    const startInput = form.elements.from;
    const endInput = form.elements.to;
    const startTime = dialog.querySelector('[data-start-time]');
    const endTime = dialog.querySelector('[data-end-time]');
    const monthFormat = new Intl.DateTimeFormat(undefined, {timeZone:'UTC', month:'long', year:'numeric'});
    const dayFormat = new Intl.DateTimeFormat(undefined, {timeZone:'UTC', month:'short', day:'numeric', year:'numeric'});
    const dayKey = day => day.toISOString().slice(0, 10);
    const midnight = key => new Date(key + 'T00:00:00Z');
    const displayDay = key => key ? dayFormat.format(midnight(key)) : '…';
    const today = dayKey(new Date());
    let start, end, month, dayInFocus;

    function setValidity() {
        const first = start && start + 'T' + startTime.value;
        const last = end && end + 'T' + endTime.value;
        const valid = first && last && startTime.value && endTime.value && first <= last;
        apply.disabled = !valid;
        preview.textContent = !start ? 'Select a start and end date.' :
            !end ? displayDay(start) + ' · Choose an end date' :
            !valid ? 'End time must be at or after the start time.' :
            displayDay(start) + ' – ' + displayDay(end);
        return valid;
    }

    function render() {
        monthLabel.textContent = monthFormat.format(month);
        const offset = (month.getUTCDay() + 6) % 7;
        const lastDay = new Date(month);
        lastDay.setUTCMonth(lastDay.getUTCMonth() + 1, 0);
        const limit = lastDay.getUTCDate();
        grid.replaceChildren();
        for (let day = 0; day < offset; day++) grid.append(document.createElement('span'));
        for (let day = 1; day <= limit; day++) {
            const date = new Date(month);
            date.setUTCDate(day);
            const key = dayKey(date);
            const button = document.createElement('button');
            button.type = 'button';
            button.textContent = day;
            button.dataset.day = key;
            button.tabIndex = key === dayInFocus ? 0 : -1;
            button.setAttribute('aria-label', displayDay(key));
            if (key === today) button.setAttribute('aria-current', 'date');
            if (key === start || key === end) button.setAttribute('aria-pressed', 'true');
            if (start && end && key > start && key < end) button.className = 'in-range';
            grid.append(button);
        }
        setValidity();
    }

    function showDay(key, focus = false) {
        const day = midnight(key);
        dayInFocus = key;
        month = day;
        month.setUTCDate(1);
        render();
        if (focus) grid.querySelector('[data-day="' + key + '"]').focus();
    }

    const currentFrom = startInput.value.slice(0, 10);
    const currentTo = endInput.value.slice(0, 10);
    trigger.querySelector('#date-range-value').textContent = currentFrom || currentTo ?
        displayDay(currentFrom) + ' – ' + displayDay(currentTo) : windowInput.selectedOptions[0].textContent;
    picker.querySelector('[data-range-fallback]').hidden = true;
    picker.querySelector('[data-range-ui]').hidden = false;

    trigger.addEventListener('click', () => {
        start = currentFrom;
        end = currentTo;
        startTime.value = startInput.value.slice(11) || '00:00';
        endTime.value = endInput.value.slice(11) || '23:59';
        for (const preset of dialog.querySelectorAll('[data-window]')) {
            preset.setAttribute('aria-pressed', String(!start && !end && preset.dataset.window === windowInput.value));
        }
        showDay(start || end || today);
        dialog.showModal();
    });
    dialog.querySelector('[data-range-close]').addEventListener('click', () => dialog.close());
    dialog.addEventListener('click', event => {
        const button = event.target.closest('button');
        if (button?.dataset.window) {
            windowInput.value = button.dataset.window;
            startInput.value = endInput.value = '';
            form.requestSubmit();
        } else if (button?.dataset.month) {
            const next = new Date(month);
            next.setUTCMonth(next.getUTCMonth() + Number(button.dataset.month));
            showDay(dayKey(next));
        } else if (button?.dataset.day) {
            const day = button.dataset.day;
            if (!start || end) {
                start = day;
                end = '';
            } else if (day < start) {
                end = start;
                start = day;
            } else {
                end = day;
            }
            for (const preset of dialog.querySelectorAll('[data-window]')) preset.setAttribute('aria-pressed', 'false');
            showDay(day, true);
        }
    });
    grid.addEventListener('keydown', event => {
        const offset = {ArrowLeft:-1, ArrowRight:1, ArrowUp:-7, ArrowDown:7}[event.key];
        if (!offset || !event.target.dataset.day) return;
        event.preventDefault();
        const day = midnight(event.target.dataset.day);
        day.setUTCDate(day.getUTCDate() + offset);
        showDay(dayKey(day), true);
    });
    dialog.addEventListener('keydown', event => {
        if (event.key === 'Enter' && event.target.type === 'time') {
            event.preventDefault();
            apply.click();
        }
    });
    startTime.addEventListener('input', setValidity);
    endTime.addEventListener('input', setValidity);
    apply.addEventListener('click', () => {
        if (!setValidity()) return;
        startInput.value = start + 'T' + startTime.value;
        endInput.value = end + 'T' + endTime.value;
        form.requestSubmit();
    });
})();
