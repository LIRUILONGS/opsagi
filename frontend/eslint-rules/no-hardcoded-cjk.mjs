const CJK = /[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]/;

// A string that reaches the interface has to come from a locale bundle, or the language
// switcher silently leaves it in Chinese. These are the attributes that render text a
// reader can see; a `className` or a GraphQL field name is data, not copy.
const COPY_ATTRIBUTES = new Set([
    'alt',
    'aria-description',
    'aria-label',
    'aria-placeholder',
    'cancelText',
    'confirmText',
    'description',
    'emptyText',
    'label',
    'placeholder',
    'title',
    'tooltip',
]);

const isCopyAttribute = (node) =>
    node.type === 'JSXAttribute' && node.name.type === 'JSXIdentifier' && COPY_ATTRIBUTES.has(node.name.name);

/** @type {import('eslint').Rule.RuleModule} */
export default {
    create(context) {
        const report = (node) =>
            context.report({
                messageId: 'hardcoded',
                node,
            });

        return {
            // A bare string between tags renders as text: <CardTitle>名称</CardTitle>.
            JSXText(node) {
                if (CJK.test(node.value) && node.value.trim() !== '') {
                    report(node);
                }
            },
            // Copy passed as a prop: placeholder="搜索…".
            JSXAttribute(node) {
                if (!isCopyAttribute(node)) {
                    return;
                }

                const { value } = node;

                if (value?.type === 'Literal' && typeof value.value === 'string' && CJK.test(value.value)) {
                    report(value);
                }
            },
            // Copy held in a constant, a toast, a zod message or a template literal.
            Literal(node) {
                if (typeof node.value === 'string' && CJK.test(node.value)) {
                    report(node);
                }
            },
            TemplateElement(node) {
                if (CJK.test(node.value.raw)) {
                    report(node);
                }
            },
        };
    },
    meta: {
        docs: {
            description: 'Interface copy must come from a locale bundle, never from a literal.',
        },
        messages: {
            hardcoded:
                'This Chinese text is hardcoded, so it stays Chinese in every language. Move it into frontend/src/locales and render it through t().',
        },
        schema: [],
        type: 'problem',
    },
};
