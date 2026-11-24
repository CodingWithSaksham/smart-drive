# Pinned to the bun that wrote bun.lock; bump both together.
FROM oven/bun:1.4.4-alpine
WORKDIR /app
COPY package.json bun.lock bunfig.toml tsconfig.json ./
RUN bun install --frozen-lockfile --production
COPY src ./src
EXPOSE 3000
USER bun
CMD ["bun", "run", "start"]
