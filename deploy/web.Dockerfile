# nginx with the static pages, running as a normal user.
#   docker build -f deploy/web.Dockerfile .

FROM nginxinc/nginx-unprivileged:1.29-alpine
COPY deploy/nginx.conf /etc/nginx/conf.d/default.conf
COPY deploy/security-headers.conf /etc/nginx/security-headers.conf
COPY web /usr/share/nginx/html
EXPOSE 8080
