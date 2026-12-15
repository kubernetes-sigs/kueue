FROM node:26-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5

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
