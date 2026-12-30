import jsxA11y from "eslint-plugin-jsx-a11y";
import reactHooks from "eslint-plugin-react-hooks";
import tseslint from "typescript-eslint";

const webSource = "apps/web/src/**/*.{js,jsx,ts,tsx}";
const sdkSource = "packages/sdk/src/**/*.{js,jsx,ts,tsx}";
const selectMessage = "下拉选择请使用项目的 CustomSelect 组件。";
const externalLinkMessage = "跨平台外链请使用 ExternalLink 或 openExternal。";
const restrictedConfirm = { name: "confirm", message: "确认操作请使用项目的 ConfirmDialog 组件。" };
const newTabAttribute = "JSXAttribute[name.name='target']" +
  ":matches([value.value=/^_blank$/i], [value.expression.value=/^_blank$/i], " +
  "[value.expression.expressions.length=0][value.expression.quasis.0.value.cooked=/^_blank$/i])";

export default [
  {
    ignores: ["**/*.test.*", "**/*.spec.*", "**/*.d.ts"],
  },
  {
    files: [webSource, sdkSource],
    linterOptions: { reportUnusedDisableDirectives: "error" },
    languageOptions: {
      parser: tseslint.parser,
      globals: { confirm: "readonly", open: "readonly", window: "readonly", self: "readonly", globalThis: "readonly" },
    },
    plugins: { "react-hooks": reactHooks, "jsx-a11y": jsxA11y },
    rules: {
      "no-restricted-globals": ["error", {
        globals: [restrictedConfirm],
        checkGlobalObject: true,
      }],
      "no-restricted-syntax": ["error",
        {
          selector: ":matches(JSXOpeningElement, JSXSelfClosingElement)[name.name='select']",
          message: selectMessage,
        },
        {
          selector: "CallExpression:matches([callee.name='createElement'], [callee.property.name='createElement'])[arguments.0.value=/^select$/i]",
          message: selectMessage,
        },
        {
          selector: ":matches(JSXOpeningElement, JSXSelfClosingElement)[name.name='a'] > " + newTabAttribute,
          message: externalLinkMessage,
        },
      ],
      "react-hooks/rules-of-hooks": "error",
      "react-hooks/exhaustive-deps": "warn",
      "jsx-a11y/alt-text": "error",
      "jsx-a11y/aria-props": "error",
      "jsx-a11y/aria-proptypes": "error",
      "jsx-a11y/control-has-associated-label": ["error", {
        // 表单字段的标签可由外层 label 提供。复合容器不按单个可点击控件检查。
        ignoreElements: ["audio", "canvas", "input", "meter", "progress", "select", "textarea", "video"],
        ignoreRoles: ["grid", "listbox", "menu", "menubar", "radiogroup", "row", "toolbar", "tree", "treegrid"],
        depth: 4,
      }],
    },
  },
  {
    files: [webSource],
    rules: {
      "no-restricted-globals": ["error", {
        globals: [restrictedConfirm, { name: "open", message: externalLinkMessage }],
        checkGlobalObject: true,
      }],
    },
  },
  {
    files: ["apps/web/src/**/*.{ts,tsx}", "packages/sdk/src/**/*.{ts,tsx}"],
    languageOptions: {
      parserOptions: { projectService: true, tsconfigRootDir: import.meta.dirname },
    },
    plugins: { "@typescript-eslint": tseslint.plugin },
    rules: {
      "@typescript-eslint/no-floating-promises": "error",
      "@typescript-eslint/no-unused-vars": ["error", {
        args: "all",
        argsIgnorePattern: "^_",
        varsIgnorePattern: "^_$",
        ignoreRestSiblings: true,
      }],
    },
  },
];
