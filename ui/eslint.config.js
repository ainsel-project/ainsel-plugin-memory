// ESLint flat config for the console bundle. Type errors are tsc's job
// (pnpm typecheck), so this is typescript-eslint's recommended set, not the
// type-checked one: the CI gate should be seconds, not a second compiler.
import js from '@eslint/js';
import tseslint from 'typescript-eslint';
import reactHooks from 'eslint-plugin-react-hooks';

export default tseslint.config(
  { ignores: ['dist/**'] },
  js.configs.recommended,
  ...tseslint.configs.recommended,
  {
    plugins: { 'react-hooks': reactHooks },
    rules: {
      // The two rules react-hooks has always shipped. Its v7 "recommended"
      // set is driven by the React compiler and flags synchronisation
      // patterns this codebase uses on purpose (a fetch effect that sets
      // loading first); those are component redesigns, not lint fixes.
      'react-hooks/rules-of-hooks': 'error',
      'react-hooks/exhaustive-deps': 'warn',
      // The codebase's own convention: an intentionally unused argument or
      // binding is named with a leading underscore.
      '@typescript-eslint/no-unused-vars': [
        'error',
        {
          argsIgnorePattern: '^_',
          varsIgnorePattern: '^_',
          caughtErrorsIgnorePattern: '^_',
        },
      ],
    },
  },
);
