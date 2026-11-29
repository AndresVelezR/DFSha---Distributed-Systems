FROM python:3.13-alpine
WORKDIR /work
COPY client/dfsha.py /usr/local/bin/dfsha
# /session keeps the token between commands. It is world-writable because
# Compose runs the client as the host user.
RUN chmod +x /usr/local/bin/dfsha && mkdir -p /session && chmod 1777 /session
ENV PYTHONUNBUFFERED=1 DFSHA_SESSION=/session/session.json DFSHA_CA=/secrets/ca.crt
ENTRYPOINT ["python", "/usr/local/bin/dfsha"]
