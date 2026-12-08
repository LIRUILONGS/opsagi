// Every JSON file in this directory is a namespace fragment, and all of them are merged into
// one flat bundle. A key is dotted and carries its area ("flows.column.title"), which keeps
// t('flows.column.title') resolvable from a component, a plain module and a test without any
// namespace bookkeeping at the call site. Adding a fragment needs no edit here.
const fragments = import.meta.glob<{ default: Record<string, unknown> }>('./*.json', { eager: true });

function flatten(
    value: Record<string, unknown>,
    prefix = '',
    out: Record<string, string> = {},
): Record<string, string> {
    for (const [key, entry] of Object.entries(value)) {
        const path = prefix ? `${prefix}.${key}` : key;

        if (entry !== null && typeof entry === 'object' && !Array.isArray(entry)) {
            flatten(entry as Record<string, unknown>, path, out);
        } else if (typeof entry === 'string') {
            out[path] = entry;
        }
    }

    return out;
}

const merged: Record<string, string> = {};

for (const [file, module] of Object.entries(fragments)) {
    const namespace = file.replace('./', '').replace(/\.json$/, '');

    for (const [key, value] of Object.entries(flatten(module.default))) {
        // common.json predates the fragments and its keys are already used bare ("nav.sessions");
        // every other fragment owns its prefix so the areas cannot collide.
        const prefixed = namespace === 'common' || key.startsWith(`${namespace}.`) ? key : `${namespace}.${key}`;

        merged[prefixed] = value;
    }
}

export default { common: merged };
