# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""`esp-morpheus admin clients ...` — the OAuth clients registered with ESP User."""

import click

from .. import output
from ..context import pass_user

# What a PUT may carry: the API refuses client_id and client_type, and the rest of a listed client is response-only.
MUTABLE_FIELDS = ('client_name', 'application_type', 'redirect_uris', 'post_logout_redirect_uris', 'grant_types',
                  'scopes', 'allowed_resources', 'default_resource', 'allowed_providers', 'require_pkce', 'first_party',
                  'logo_uri', 'allow_sign_up')

# What a client file may set: the API silently drops any other key, so `apply` refuses it instead.
FILE_FIELDS = ('client_id', 'client_type', *MUTABLE_FIELDS)

# Each repeatable flag, as click names its parameter, and the client field it sets.
LIST_FIELDS = {'redirect_uri': 'redirect_uris', 'post_logout_redirect_uri': 'post_logout_redirect_uris',
               'grant': 'grant_types', 'scope': 'scopes', 'resource': 'allowed_resources',
               'provider': 'allowed_providers'}

# Each single-value flag, as click names its parameter, and the client field it sets.
VALUE_FIELDS = {'application_type': 'application_type', 'default_resource': 'default_resource', 'logo': 'logo_uri'}

# What `update --clear` may empty or drop, named as its flag; the API requires client_name and keeps application_type when a PUT omits it.
CLEARABLE = {**{flag.replace('_', '-'): field for flag, field in LIST_FIELDS.items()},
             'default-resource': 'default_resource', 'logo': 'logo_uri'}

# The on/off flags, each named as the client field it sets.
BOOL_FIELDS = ('first_party', 'require_pkce', 'allow_sign_up')

_FIELD_OPTIONS = [
    click.option('--name', help='The name the consent screen shows.'),
    click.option('--redirect-uri', multiple=True, help='A redirect URI; repeat for several.'),
    click.option('--post-logout-redirect-uri', multiple=True, help='Where sign-out may return; repeat for several.'),
    click.option('--grant', multiple=True,
                 help='authorization_code, refresh_token or client_credentials; repeat for several.'),
    click.option('--scope', multiple=True, help='A scope the client may request; repeat for several.'),
    click.option('--resource', multiple=True,
                 help='An RFC 8707 resource the client may request a token for; repeat for several. '
                      'A client with none gets no token.'),
    click.option('--default-resource', help='The resource a token is for when a sign-in names none; one of --resource.'),
    click.option('--provider', multiple=True,
                 help='An identity provider the client offers at sign-in; none means all of them.'),
    click.option('--application-type', type=click.Choice(['web', 'native']),
                 help='native for an app on a device, which must be public and redirect to its own scheme '
                      'or loopback; web otherwise.'),
    click.option('--first-party/--third-party', default=None,
                 help="A client we ship signs in with no consent screen and may manage the person's own sessions."),
    click.option('--require-pkce/--no-require-pkce', default=None,
                 help='Whether a sign-in must use PKCE; the API forces it on for a public client.'),
    click.option('--logo', type=click.Path(exists=True, dir_okay=False), callback=output.logo_data_uri,
                 metavar='FILE', help='A PNG, JPEG or WebP of at most 4 KiB shown on the consent screen.'),
    click.option('--sign-up/--no-sign-up', 'allow_sign_up', default=None,
                 help="Whether this client's sign-in page offers account creation."),
]


def _field_options(f):
    for decorator in reversed(_FIELD_OPTIONS):
        f = decorator(f)
    return f


@click.group('clients')
def clients():
    """Register and inspect the OAuth clients that may sign people in."""



def _given_fields(name, flags):
    """The fields a command line sets; a repeatable flag given at all replaces that whole list."""
    fields = {field: list(flags[flag]) for flag, field in LIST_FIELDS.items() if flags[flag]}
    fields.update({field: flags[field] for field in BOOL_FIELDS if flags[field] is not None})
    fields.update({field: flags[flag] for flag, field in VALUE_FIELDS.items() if flags[flag]})
    if name:
        fields['client_name'] = name
    return fields


def _all_clients(user, secrets=False):
    response = user.list_oauth_clients(get_secret=secrets)
    if response.status_code != 200:
        output.emit_response(response)
    return response.json().get('clients', [])


def _client(user, client_id, secrets=False):
    """The one client, from the list: the API has no per-client read."""
    found = next((c for c in _all_clients(user, secrets) if c.get('client_id') == client_id), None)
    if found is None:
        output.fail(f"No client {client_id!r} is registered")
    return found


@clients.command('list')
@click.option('--secrets', is_flag=True, help="Include confidential clients' secrets.")
@pass_user
def list_clients(user, secrets):
    """List the registered clients."""
    columns = ['client_id', 'client_name', 'client_type', 'first_party']
    if secrets:
        columns.append('client_secret')
    rows = sorted(_all_clients(user, secrets), key=lambda c: c.get('client_id', ''))
    output.emit_table(columns, [[c.get(column, '') for column in columns] for c in rows])


@clients.command('show')
@click.argument('client_id')
@click.option('--secrets', is_flag=True, help="Include a confidential client's secret.")
@pass_user
def show_client(user, client_id, secrets):
    """Show everything registered for CLIENT_ID."""
    output.emit_json(_client(user, client_id, secrets))


@clients.command('create')
@click.argument('client_id')
@click.option('--type', 'client_type', type=click.Choice(['public', 'confidential']), required=True,
              help='public for a browser or app holding no secret; confidential for a server.')
@_field_options
@pass_user
def create_client(user, client_id, client_type, name, **flags):
    """Register CLIENT_ID. A confidential client's secret is printed once, here."""
    body = {'client_id': client_id, 'client_type': client_type, **_given_fields(name, flags)}
    output.emit_response(user.create_oauth_client(body), f"Registered {client_id}")


@clients.command('update')
@click.argument('client_id')
@_field_options
@click.option('--clear', multiple=True, type=click.Choice(sorted(CLEARABLE)),
              help='Empty a list, or drop the default resource or logo; repeat for several.')
@pass_user
def update_client(user, client_id, name, clear, **flags):
    """Change the fields given for CLIENT_ID and keep every other one as it is.

    A list flag replaces its whole list: `--redirect-uri a --redirect-uri b` leaves exactly a and b. To change the whole client from a file, use `clients apply`.
    """
    given = _given_fields(name, flags)
    cleared = {CLEARABLE[flag] for flag in clear}
    both = sorted(set(given) & cleared)
    if both:
        raise click.UsageError(f"{', '.join(both)} is both set and cleared.")
    current = _client(user, client_id)
    # PUT replaces the whole client, so everything not given is sent back unchanged.
    body = {field: current[field] for field in MUTABLE_FIELDS if field in current}
    body.update(given)
    for field in cleared:
        if field in LIST_FIELDS.values():
            body[field] = []
        else:
            body.pop(field, None)
    output.emit_response(user.put_oauth_client(client_id, body), f"Updated {client_id}")


def _file_clients(path):
    """The clients a file names, each checked before anything is written: {"clients": [{...}, {...}]} -> both, {...} -> [{...}]."""
    content = output.read_json_file(path, 'client file')
    entries = content.get('clients', [content]) if isinstance(content, dict) else None
    if not isinstance(entries, list) or not all(isinstance(entry, dict) for entry in entries):
        output.fail(f'{path} must hold one client object, or {{"clients": [...]}} of them')
    for entry in entries:
        name = entry.get('client_id', 'a client')
        missing = [field for field in ('client_id', 'client_type') if not entry.get(field)]
        if missing:
            output.fail(f"{name} in {path} needs {' and '.join(missing)}")
        unknown = sorted(set(entry) - set(FILE_FIELDS))
        if unknown:
            output.fail(f"{name} in {path} sets {', '.join(unknown)}, which the API does not take; "
                        f"a client may set {', '.join(FILE_FIELDS)}")
    return entries


@clients.command('apply')
@click.argument('client_file', type=click.Path(exists=True, dir_okay=False))
@pass_user
def apply_clients(user, client_file):
    """Register every client in CLIENT_FILE, replacing any already registered under its id.

    Each client takes the API's field names. A registered client is replaced whole, so a field the file leaves out is cleared, except application_type and allow_sign_up, which keep their stored value. data/examples/oauth_clients.example.json in this package shows the format.
    """
    entries = _file_clients(client_file)
    registered = {client['client_id']: client.get('client_type') for client in _all_clients(user)}
    for entry in entries:
        client_id, client_type = entry['client_id'], entry['client_type']
        if registered.get(client_id, client_type) != client_type:
            output.fail(f"{client_id} is registered as {registered[client_id]} and client_type cannot change; "
                        f"delete it first to register it as {client_type}")
    for entry in entries:
        client_id = entry['client_id']
        if client_id in registered:
            body = {field: entry[field] for field in MUTABLE_FIELDS if field in entry}
            output.emit_response(user.put_oauth_client(client_id, body), f"Replaced {client_id}")
        else:
            output.emit_response(user.create_oauth_client(dict(entry)), f"Registered {client_id}")


@clients.command('delete')
@click.argument('client_id')
@pass_user
def delete_client(user, client_id):
    """Delete CLIENT_ID; its tokens stop refreshing."""
    output.emit_response(user.delete_oauth_client(client_id), f"Deleted {client_id}")
