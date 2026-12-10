import js from "@eslint/js";
import globals from "globals";
import { defineConfig, globalIgnores } from "eslint/config";
import pluginCypress from "eslint-plugin-cypress";

export default defineConfig([
  globalIgnores([
    "node_modules",
    "cypress/screenshots",
    "cypress/videos",
    "cypress/downloads",
    "cypress/reports",
  ]),
  {
    files: ["**/*.{js,mjs}"],
    plugins: { js },
    extends: ["js/recommended"],
    languageOptions: { globals: globals.browser },
  },
  {
    files: ["cypress/**/*.{js,jsx}", "**/*.cy.{js,jsx}"],
    extends: [pluginCypress.configs.recommended],
    rules: {
      "cypress/no-unnecessary-waiting": "error",
      "cypress/no-assigning-return-values": "error",
      "cypress/unsafe-to-chain-command": "error",
      "cypress/no-async-tests": "error",
      "cypress/no-pause": "warn",
      "cypress/no-force": "warn",
    },
  },
  {
    files: ["*.config.js"],
    languageOptions: { globals: globals.node },
  },
]);
