FROM node:26-alpine@sha256:86e5f875d14818ce8131f24a3e8936c20694140045b8f03b645e60534852424e

# Set working directory
WORKDIR /app

# Copy package files
COPY package*.json ./

# Skip downloading the binary since this only runs npm checks
ENV CYPRESS_INSTALL_BINARY=0

# Install ALL dependencies (including dev dependencies needed by the checks)
RUN npm install

# Copy source files
COPY . .

ARG NPM_SCRIPT
RUN npm run "${NPM_SCRIPT}"
