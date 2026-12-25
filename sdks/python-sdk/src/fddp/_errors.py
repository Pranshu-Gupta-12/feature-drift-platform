class FddpError(Exception):
    """Something could not be sent; the text says what to do. It never holds the API key."""


class InvalidData(FddpError):
    """The data does not fit the model version. `problems` names each one."""

    def __init__(self, *problems: str):
        super().__init__("; ".join(problems))
        self.problems = list(problems)


class NotAllowed(FddpError):
    """The API key was refused."""


class NotFound(FddpError):
    """This workspace has no such model version."""


class Unavailable(FddpError):
    """The site could not be reached or stayed busy, also after trying again."""
