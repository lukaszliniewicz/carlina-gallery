# Security policy

## Reporting a vulnerability

Please do not open a public issue. On GitHub, open this repository's
**Security and quality** tab (it may be under the "…" menu), choose
**Report a vulnerability**, fill in the form and submit it. Only you and I can see the
report.

It helps to include:

- the version, which `docker compose exec gallery galleryd --version` shows;
- how Carlina Gallery is reached: private network, own domain, or a development
  setup;
- the steps to reproduce the problem, and what an attacker gains;
- logs or screenshots with passwords, tokens and private photos removed.

I maintain Carlina Gallery alone and cannot promise a fixed response time. I will
confirm that I have read the report, tell you whether I can reproduce it, and agree
with you when to publish the details. I will credit you unless you prefer
otherwise.

Fixes go into the next release, and I do not repair older ones.

## What counts

Anything that lets someone read, change or destroy data they should not reach is in
scope, for example:

- getting past sign-in, library membership or roles;
- reading stored passwords, keys or original files;
- a photo or a file name that makes the server run something or read another file;
- making the server call internal addresses through a photo source or an AI service;
- text in a photo that makes AI processing act beyond its permissions.

An administrator of the server can read everything on it, and the development setup
uses plain HTTP and a database without a password inside its own network. Neither is
a vulnerability by itself.
