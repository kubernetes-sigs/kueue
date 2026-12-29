# Makefile for Frontend App

# Default target: build the app
.PHONY: all
all: install build

# Build target: runs the production build
.PHONY: build
build:
	npm run build

# Install target: retrieves npm dependencies
.PHONY: install
install:
	npm install

# Run target: serves the built app
.PHONY: run
run:
	npm run serve

# Debug target: runs the app in development mode
.PHONY: debug
debug:
	npm start

# Test target: runs unit tests
.PHONY: test
test:
	npm test

# Test coverage target: runs unit tests and reports their coverage
.PHONY: test-coverage
test-coverage:
	npm run test:coverage

# Lint target: runs linter
.PHONY: lint
lint:
	npm run lint

# Format target: formats sources with Prettier
.PHONY: format
format:
	npm run format

# Format check target: checks the Prettier formatting
.PHONY: format-check
format-check:
	npm run format:check

# Typecheck target: checks the TypeScript types
.PHONY: typecheck
typecheck:
	npm run typecheck

# Clean target: cleans the build directory
.PHONY: clean
clean:
	rm -rf build


