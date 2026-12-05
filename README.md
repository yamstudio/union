# union

A shared home for small, single-user apps.

Each of my small apps has been getting its own database and its own app service, and every new one repeats the same
setup. That is the right shape for a team and the wrong one for a hobbyist: the running cost and the setup effort grow
with every app, and the whole thing is tied to one cloud. This project works out a cheaper, lower-maintenance and more
portable way to host them, with the same Terraform and GitHub workflow I already like.

Nothing is built yet. The problem is in [`docs/PROBLEM.md`](docs/PROBLEM.md) and the options being weighed are in
[`docs/OPTIONS.md`](docs/OPTIONS.md).
