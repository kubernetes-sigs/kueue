FROM node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33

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
