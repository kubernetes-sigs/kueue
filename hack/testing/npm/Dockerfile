FROM node:26-alpine@sha256:dbaa92e5758cbbcf85d65d5403fdb530fe3442cbe8c6dbfb7ef23365450d5070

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
