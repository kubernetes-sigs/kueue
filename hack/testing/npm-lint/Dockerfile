FROM node:26-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5

WORKDIR /app

COPY package*.json ./

# Skip downloading the Cypress binary since this only runs linters
ENV CYPRESS_INSTALL_BINARY=0

RUN npm install

COPY . .

RUN npm run lint
