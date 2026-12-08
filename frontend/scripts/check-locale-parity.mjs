// Every language must carry exactly the keys the source language has. A missing key shows the
// Chinese sentence to a Japanese reader; an extra key is dead weight nobody will notice. Run
// from frontend/: node scripts/check-locale-parity.mjs
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';

const ROOT = new URL('../src/locales/', import.meta.url).pathname.replace(/^\/([A-Za-z]:)/, '$1');
const SOURCE = 'zh-CN';

function flatten(value, prefix = '', out = new Map()) {
    for (const [key, entry] of Object.entries(value)) {
        const path = prefix ? `${prefix}.${key}` : key;

        if (entry && typeof entry === 'object' && !Array.isArray(entry)) {
            flatten(entry, path, out);
        } else {
            out.set(path, entry);
        }
    }

    return out;
}

function loadLocale(code) {
    const dir = join(ROOT, code);
    const result = {};

    for (const file of readdirSync(dir)) {
        if (!file.endsWith('.json')) {
            continue;
        }

        const namespace = file.slice(0, -'.json'.length);
        result[namespace] = flatten(JSON.parse(readFileSync(join(dir, file), 'utf8')));
    }

    return result;
}

function localeDirs() {
    return readdirSync(ROOT).filter((entry) => {
        try {
            return statSync(join(ROOT, entry)).isDirectory();
        } catch {
            return false;
        }
    });
}

const source = loadLocale(SOURCE);
const sourceTotal = Object.values(source).reduce((sum, ns) => sum + ns.size, 0);
let failures = 0;

for (const code of localeDirs().sort()) {
    if (code === SOURCE) {
        continue;
    }

    const target = loadLocale(code);

    for (const [namespace, keys] of Object.entries(source)) {
        const translated = target[namespace] ?? new Map();
        const missing = [...keys.keys()].filter((key) => !translated.has(key));
        const extra = [...translated.keys()].filter((key) => !keys.has(key));

        if (missing.length > 0) {
            console.error(`FAIL ${code}/${namespace}: missing ${missing.length} key(s)`);

            for (const key of missing.slice(0, 20)) {
                console.error(`  - ${key}`);
            }

            failures += missing.length;
        }

        if (extra.length > 0) {
            console.error(`FAIL ${code}/${namespace}: ${extra.length} key(s) the source does not have`);

            for (const key of extra.slice(0, 20)) {
                console.error(`  + ${key}`);
            }

            failures += extra.length;
        }
    }

    for (const namespace of Object.keys(target)) {
        if (!(namespace in source)) {
            console.error(`FAIL ${code}/${namespace}: namespace does not exist in ${SOURCE}`);
            failures += 1;
        }
    }
}

if (failures > 0) {
    console.error(`\n${failures} locale parity problem(s); ${sourceTotal} source keys in ${SOURCE}.`);
    process.exit(1);
}

console.log(`locale parity OK: ${sourceTotal} keys in ${localeDirs().length} language(s).`);
